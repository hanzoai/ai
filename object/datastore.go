// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Direct Datastore datastore client — the OLAP ledger transport.
//
// This is the ONE way the cloud runtime reaches the analytics datastore
// (Datastore, deployed as `datastore` / `insights-datastore` in-cluster). It
// backs the hanzo.cloud_usage usage ledger (console2 Overview + admin god-view)
// and the hanzo.observations trace ledger.
//
// WHY NOT ZAP. The prior design routed these through a ZAP "datastore peer"
// (see object/zap.go), which required (a) object.InitZap() — a node the UNIFIED
// cloud binary deliberately never starts (its ZAP listener lives only in
// cmd/aid), and (b) a ZAP server on the datastore's :9999 — which does not
// exist (the datastore image is Datastore behind nginx on :8123/:9000, no ZAP
// bridge). So the peer never connected, DatastoreEnabled() was always false,
// and BOTH the read (get-cloud-usages) and write (zapWriteUsage/zapWriteTrace)
// paths were dead. The datastore speaks Datastore's own protocol; we speak it
// directly — the same hanzo-ds/go recipe cloud's audit OLAP mirror and the
// insights/o11y stack already uses. No sidecar, no bridge, one transport.
//
// InitDatastore is called from the SHARED Bootstrap (bootstrap.go), so it runs
// identically in the standalone (cmd/aid) and the embedded unified cloud binary
// with no boot-order or listener coupling. It is opt-in: with no DATASTORE_ADDR
// the ledger stays honest-empty (DatastoreEnabled() == false) rather than
// fabricating zeros.
package object

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	datastore "github.com/hanzo-ds/go"
	"github.com/hanzo-ds/go/lib/driver"
	"hanzo.ai/ai/log"
	"zap-proto.io/go/transport"
)

// DatastoreZTDialFunc dials a logical Hanzo Zero Trust (hanzozt) service name
// (e.g. "datastore") over the process's shared fabric context.
type DatastoreZTDialFunc func(ctx context.Context, service string) (net.Conn, error)

// ── Package state ───────────────────────────────────────────────────────
var (
	datastoreConn   driver.Conn
	datastoreMu     sync.RWMutex
	datastoreReady  atomic.Bool
	datastoreWanted atomic.Bool
	datastoreZTMu   sync.RWMutex
	datastoreZTDial DatastoreZTDialFunc
)

// RegisterDatastoreZTDialer installs the process-wide Hanzo Zero Trust dialer
// used whenever DATASTORE_ADDR addresses a *.zt or zt:// logical service.
func RegisterDatastoreZTDialer(fn DatastoreZTDialFunc) {
	datastoreZTMu.Lock()
	datastoreZTDial = fn
	datastoreZTMu.Unlock()
}

func registeredDatastoreZTDialer() DatastoreZTDialFunc {
	datastoreZTMu.RLock()
	fn := datastoreZTDial
	datastoreZTMu.RUnlock()
	return fn
}

func parseDatastoreZTAddr(raw string) (service, dialAddr string, isZT bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", raw, false
	}
	explicitZT := false
	if idx := strings.Index(s, "://"); idx >= 0 {
		scheme := strings.ToLower(strings.TrimSpace(s[:idx]))
		for _, tok := range strings.Split(scheme, "+") {
			if tok == "zt" {
				explicitZT = true
				break
			}
		}
		s = s[idx+3:]
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if at := strings.LastIndexByte(s, '@'); at >= 0 {
		s = s[at+1:]
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		host, port = s, ""
	}
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" {
		return "", raw, false
	}
	if port == "" {
		port = "9010"
	}
	if strings.HasSuffix(host, ".zt") {
		svc := strings.TrimSuffix(host, ".zt")
		if svc == "" {
			return "", raw, false
		}
		return svc, net.JoinHostPort(svc+".zt", port), true
	}
	if explicitZT {
		return host, net.JoinHostPort(host+".zt", port), true
	}
	return "", raw, false
}

const defaultDatastoreTLSDir = "/etc/hanzo/datastore-tls"

var datastoreDefaultTLSDir = defaultDatastoreTLSDir

func datastoreOptions(addr, db, user, pass string) *datastore.Options {
	opts := &datastore.Options{
		Addr:        []string{addr},
		Auth:        datastore.Auth{Database: db, Username: user, Password: pass},
		DialTimeout: 5 * time.Second,
	}
	if svc, norm, isZT := parseDatastoreZTAddr(addr); isZT {
		opts.Addr = []string{norm}
		opts.DialContext = func(ctx context.Context, _ string) (net.Conn, error) {
			fn := registeredDatastoreZTDialer()
			if fn == nil {
				return nil, errors.New("datastore: zt:// dialer not registered (call object.RegisterDatastoreZTDialer)")
			}
			return fn(ctx, svc)
		}
	} else if hp := datastoreDialHostPort(addr); hp != "" {
		opts.Addr = []string{hp}
	}
	if isDatastoreHTTPAddr(addr) {
		opts.Protocol = datastore.HTTP
	}
	if err := configureDatastoreTLS(addr, opts); err != nil {
		log.Warn("datastore: tls config %s: %v", addr, err)
		baseDial := opts.DialContext
		tlsErr := err
		opts.DialContext = func(context.Context, string) (net.Conn, error) {
			if baseDial != nil {
				// Surface configuration failure instead of silently downgrading.
				return nil, tlsErr
			}
			return nil, tlsErr
		}
	}
	return opts
}

func datastoreDialHostPort(raw string) string {
	s := strings.TrimSpace(raw)
	if !strings.Contains(s, "://") {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(u.Host); err == nil {
		return u.Host
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "https+zt":
		return net.JoinHostPort(u.Hostname(), "8443")
	case "http", "http+zt":
		return net.JoinHostPort(u.Hostname(), "8123")
	case "tcps", "tcps+zt", "clickhouses", "clickhouses+zt":
		return net.JoinHostPort(u.Hostname(), "9440")
	default:
		return net.JoinHostPort(u.Hostname(), "9000")
	}
}

func isDatastoreSecureAddr(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return false
		}
		switch strings.ToLower(u.Scheme) {
		case "https", "https+zt", "tcps", "tcps+zt", "clickhouses", "clickhouses+zt":
			return true
		}
		q := u.Query()
		if v := strings.TrimSpace(q.Get("secure")); v != "" {
			if b, err := strconv.ParseBool(v); err == nil && b {
				return true
			}
		} else if q.Has("secure") {
			return true
		}
		if p := u.Port(); p == "9440" || p == "8443" {
			return true
		}
		return false
	}
	if _, port, err := net.SplitHostPort(s); err == nil {
		return port == "9440" || port == "8443"
	}
	return false
}

func isDatastoreHTTPAddr(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return false
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "http+zt", "https+zt":
			return true
		}
		if p := u.Port(); p == "8123" || p == "8443" {
			return true
		}
		return false
	}
	if _, port, err := net.SplitHostPort(s); err == nil {
		return port == "8123" || port == "8443"
	}
	return false
}

func needsDatastoreTLS(addr string, target string) bool {
	if isDatastoreSecureAddr(addr) || isDatastoreSecureAddr(target) {
		return true
	}
	if v := strings.TrimSpace(os.Getenv("DATASTORE_TLS")); v != "" {
		if b, err := strconv.ParseBool(v); err == nil && b {
			return true
		}
	}
	for _, k := range []string{
		"HANZO_DATASTORE_TLS_DIR",
		"HANZO_DATASTORE_TLS_CERT",
		"HANZO_DATASTORE_TLS_KEY",
		"HANZO_DATASTORE_TLS_CA",
	} {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			return true
		}
	}
	return false
}

func configureDatastoreTLS(addr string, opts *datastore.Options) error {
	target := addr
	if len(opts.Addr) > 0 && opts.Addr[0] != "" {
		target = opts.Addr[0]
	}
	if !needsDatastoreTLS(addr, target) {
		return nil
	}
	cert, key, ca, err := resolveDatastoreTLSFiles()
	if err != nil {
		return err
	}
	base := &tls.Config{}
	if ca != "" {
		caPEM, err := os.ReadFile(ca)
		if err != nil {
			return fmt.Errorf("read CA %s: %w", ca, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return fmt.Errorf("no valid certificates in CA %s", ca)
		}
		base.RootCAs = pool
	}
	var certCN string
	if cert != "" && key != "" {
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return fmt.Errorf("load client keypair (%s, %s): %w", cert, key, err)
		}
		if len(pair.Certificate) > 0 {
			leaf, err := x509.ParseCertificate(pair.Certificate[0])
			if err != nil {
				return fmt.Errorf("parse client leaf cert %s: %w", cert, err)
			}
			pair.Leaf = leaf
			certCN = strings.TrimSpace(leaf.Subject.CommonName)
		}
		base.Certificates = []tls.Certificate{pair}
	}
	sn := strings.TrimSpace(os.Getenv("HANZO_DATASTORE_TLS_SERVER_NAME"))
	if sn == "" {
		sn = extractDatastoreHost(target)
		if net.ParseIP(sn) != nil {
			sn = ""
		}
	}
	base.ServerName = sn
	tlsCfg := transport.PQTLSConfig(base)
	opts.TLS = tlsCfg
	if certCN != "" {
		user := strings.TrimSpace(opts.Auth.Username)
		if (user == "" || user == "default") && opts.Auth.Password == "" {
			opts.Auth.Username = certCN
		} else if user == certCN {
			opts.Auth.Password = ""
		}
	}
	// hanzo-ds/go native conn skips tls.DialWithDialer when DialContext is set.
	if opts.DialContext != nil && opts.Protocol == datastore.Native {
		baseDial := opts.DialContext
		opts.DialContext = func(ctx context.Context, dialAddr string) (net.Conn, error) {
			rawConn, err := baseDial(ctx, dialAddr)
			if err != nil {
				return nil, err
			}
			cfg := tlsCfg.Clone()
			if cfg.ServerName == "" {
				h := extractDatastoreHost(dialAddr)
				if net.ParseIP(h) == nil {
					cfg.ServerName = h
				}
			}
			tlsConn := tls.Client(rawConn, cfg)
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				_ = rawConn.Close()
				return nil, err
			}
			return tlsConn, nil
		}
	}
	return nil
}

func resolveDatastoreTLSFiles() (cert, key, ca string, err error) {
	dir := strings.TrimSpace(os.Getenv("HANZO_DATASTORE_TLS_DIR"))
	cert = strings.TrimSpace(os.Getenv("HANZO_DATASTORE_TLS_CERT"))
	key = strings.TrimSpace(os.Getenv("HANZO_DATASTORE_TLS_KEY"))
	ca = strings.TrimSpace(os.Getenv("HANZO_DATASTORE_TLS_CA"))
	explicit := dir != "" || cert != "" || key != "" || ca != ""
	if !explicit {
		if datastoreDefaultTLSDir == "" {
			return "", "", "", nil
		}
		c := filepath.Join(datastoreDefaultTLSDir, "tls.crt")
		k := filepath.Join(datastoreDefaultTLSDir, "tls.key")
		a := filepath.Join(datastoreDefaultTLSDir, "ca.crt")
		if datastoreFileExists(c) && datastoreFileExists(k) {
			cert, key = c, k
		}
		if datastoreFileExists(a) {
			ca = a
		}
		return cert, key, ca, nil
	}
	if dir != "" {
		if cert == "" {
			cert = filepath.Join(dir, "tls.crt")
		}
		if key == "" {
			key = filepath.Join(dir, "tls.key")
		}
		if ca == "" {
			cand := filepath.Join(dir, "ca.crt")
			if datastoreFileExists(cand) {
				ca = cand
			}
		}
	}
	if (cert == "") != (key == "") {
		return "", "", "", fmt.Errorf("both HANZO_DATASTORE_TLS_CERT and HANZO_DATASTORE_TLS_KEY must be set")
	}
	if cert != "" {
		if !datastoreFileExists(cert) {
			return "", "", "", fmt.Errorf("cert not found: %s", cert)
		}
		if !datastoreFileExists(key) {
			return "", "", "", fmt.Errorf("key not found: %s", key)
		}
	}
	if ca != "" && !datastoreFileExists(ca) {
		return "", "", "", fmt.Errorf("ca not found: %s", ca)
	}
	return cert, key, ca, nil
}

func datastoreFileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func extractDatastoreHost(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil {
			return u.Hostname()
		}
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		return host
	}
	return s
}

// ── Initialization ──────────────────────────────────────────────────────

// InitDatastore opens the Datastore connection that backs the usage +
// observability ledgers. Opt-in via DATASTORE_ADDR (host:port of the native
// port, default 9000). Non-fatal and asynchronous: a transient datastore
// outage at boot must never take down the cloud process, so it retries in the
// background and only latches ready once a Ping succeeds. Until then
// DatastoreEnabled() reports false and the ledger surfaces an honest
// "unavailable" instead of blocking boot.
//
// Config (all from env / KMS-injected secrets, never hard-coded):
//
//	DATASTORE_ADDR      host:9000 of the datastore native port (enables the ledger)
//	DATASTORE_DB        database (default "hanzo")
//	DATASTORE_USER      user     (default "default")
//	DATASTORE_PASSWORD  password (KMS-backed secret)
func InitDatastore() {
	addr := strings.TrimSpace(os.Getenv("DATASTORE_ADDR"))
	if addr == "" {
		log.Info("datastore: disabled (set DATASTORE_ADDR to enable the Datastore usage/observability ledger)")
		return
	}
	datastoreWanted.Store(true)
	go connectDatastore(addr)
	startUsageOutbox()
}

// connectDatastore dials Datastore with bounded retry/backoff and latches the
// connection on the first successful Ping. datastore-go's own pool reconnects
// transparently after that, so this only needs to win once.
func connectDatastore(addr string) {
	db := datastoreEnv("DATASTORE_DB", "hanzo")
	user := datastoreEnv("DATASTORE_USER", "default")
	pass := os.Getenv("DATASTORE_PASSWORD")

	// There is no last attempt: a warehouse that was away when this process started
	// is still the one its rows are kept for.
	for attempt := 1; ; attempt++ {
		conn, err := datastore.Open(datastoreOptions(addr, db, user, pass))
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err = conn.Ping(ctx)
			cancel()
			if err == nil {
				// Self-provision the ledger database. The hanzo.cloud_usage /
				// hanzo.observations DDL (Ensure*Table) qualifies by database, so the
				// database must exist first. CREATE DATABASE is not scoped to the
				// connection's default db, so this works even though Auth.Database
				// names a db that may not exist yet. Non-fatal: a warn (not a hard
				// fail) keeps connect resilient when the db already exists but the
				// user lacks CREATE DATABASE — Ensure*Table is then the authority.
				ddctx, ddcancel := context.WithTimeout(context.Background(), 5*time.Second)
				if derr := conn.Exec(ddctx, "CREATE DATABASE IF NOT EXISTS "+db); derr != nil {
					log.Warn("datastore: ensure database %q: %v", db, derr)
				}
				ddcancel()

				datastoreMu.Lock()
				datastoreConn = conn
				datastoreMu.Unlock()
				datastoreReady.Store(true)
				log.Info("datastore: connected to Datastore at %s (db=%s)", addr, db)
				return
			}
			_ = conn.Close()
		}
		log.Warn("datastore: connect %s attempt %d: %v", addr, attempt, err)
		time.Sleep(min(time.Duration(attempt)*2*time.Second, time.Minute))
	}
}

// DatastoreConfigured reports whether this service has a warehouse, connected or
// not: the write path keeps rows for one that is away.
func DatastoreConfigured() bool { return datastoreWanted.Load() }

// DatastoreEnabled reports whether the Datastore ledger connection is live. The
// read path gates on it to return an honest "unavailable" (not fake zeros).
func DatastoreEnabled() bool { return datastoreReady.Load() }

// ── Exec / Query ────────────────────────────────────────────────────────

// DatastoreExec runs a DDL or INSERT against Datastore. `?` placeholders are
// bound positionally from args (datastore-go renders them into the statement).
func DatastoreExec(ctx context.Context, stmt string, args ...any) error {
	datastoreMu.RLock()
	conn := datastoreConn
	datastoreMu.RUnlock()
	if conn == nil {
		return fmt.Errorf("datastore: not connected")
	}
	return conn.Exec(ctx, stmt, args...)
}

// DatastoreQuery runs a SELECT and returns rows as column→value maps, decoding
// each column into its native Datastore scan type (uint64, string, time.Time,
// float64, …). The cloud_usage read layer's cu* coercers accept those native
// types, so callers never touch reflect. Symmetric to DatastoreExec.
func DatastoreQuery(ctx context.Context, query string, args ...any) ([]map[string]any, error) {
	datastoreMu.RLock()
	conn := datastoreConn
	datastoreMu.RUnlock()
	if conn == nil {
		return nil, fmt.Errorf("datastore: not connected")
	}
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols := rows.Columns()
	types := rows.ColumnTypes()
	out := make([]map[string]any, 0, 16)
	for rows.Next() {
		dest := make([]any, len(cols))
		for i := range dest {
			dest[i] = reflect.New(types[i].ScanType()).Interface() // *T for the column's native type
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("datastore scan: %w", err)
		}
		m := make(map[string]any, len(cols))
		for i, c := range cols {
			m[c] = reflect.ValueOf(dest[i]).Elem().Interface()
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("datastore rows: %w", err)
	}
	return out, nil
}

func datastoreEnv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
