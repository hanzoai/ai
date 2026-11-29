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

// Package placement states where an organization's model calls may run: the
// policy modes shared with the app and the CLI, and the one rule that admits or
// refuses an endpoint for a call (HIP-0510 "Sovereign placement profile", HIP-0043
// "Local and browser execution profile", HIP-1414 §7; the WorkspaceBlueprint
// contract of hanzoai/hips#33 carries this policy as its `placement` block).
//
// A LEAF, on purpose: the HTTP filter, the family guard, the route-row cascades,
// the decision client and the ZAP doors all ask the same function, and a host or a
// client that kept its own copy of these spellings would silently disagree the day
// one changed here.
//
// Four modes, each strictly narrower than the one before it:
//
//	cloud      every provider the platform routes to (the default; today's behaviour).
//	hybrid     the organization's listed endpoints, and a remote provider only where
//	           a grant names that provider for the call's workload and data class.
//	private    the listed endpoints only. No grant opens a remote provider, and an
//	           outage of a listed endpoint is a refusal, never a fallback elsewhere.
//	sovereign  private, and every hop a call passes through (the family service, the
//	           decision service) must be a listed endpoint too, not only the endpoint
//	           that executes it.
//
// What cannot be checked is not sent: an endpoint nobody states, a route that was
// never read, a policy that cannot be read — each is a refusal outside cloud.
package placement

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// Mode is how far an organization's calls may travel.
type Mode string

const (
	Cloud     Mode = "cloud"
	Hybrid    Mode = "hybrid"
	Private   Mode = "private"
	Sovereign Mode = "sovereign"
)

// Modes is every mode, narrowest last.
var Modes = []Mode{Cloud, Hybrid, Private, Sovereign}

func (m Mode) rank() int { return slices.Index(Modes, m) }

// Known reports whether m is one of Modes.
func (m Mode) Known() bool { return m.rank() >= 0 }

// ParseMode reads a mode as written ("" is cloud); ok is false for any other word.
func ParseMode(s string) (Mode, bool) {
	m := Mode(strings.ToLower(strings.TrimSpace(s)))
	if m == "" {
		return Cloud, true
	}
	return m, m.Known()
}

// Stricter is the narrower of two modes: a request may tighten its organization's
// mode, never widen it.
func Stricter(a, b Mode) Mode {
	if b.rank() > a.rank() {
		return b
	}
	return a
}

// Workload is the kind of call, which a grant names.
type Workload string

const (
	Chat       Workload = "chat"
	Embeddings Workload = "embeddings"
	Rerank     Workload = "rerank"
	Image      Workload = "image"
	Audio      Workload = "audio"
	Video      Workload = "video"
	Decision   Workload = "decision"
)

// Workloads is every workload.
var Workloads = []Workload{Chat, Embeddings, Rerank, Image, Audio, Video, Decision}

// Class is how sensitive a call's data is, which a grant names.
type Class string

const (
	Public       Class = "public"
	Internal     Class = "internal"
	Confidential Class = "confidential"
	Restricted   Class = "restricted"
)

// Classes is every data class, most sensitive last.
var Classes = []Class{Public, Internal, Confidential, Restricted}

// DefaultClass is the class of a call that states none: sensitive until said
// otherwise, so an unlabelled call is never covered by a grant written for public
// data.
const DefaultClass = Confidential

// ParseClass reads a data class as written ("" is DefaultClass).
func ParseClass(s string) (Class, bool) {
	c := Class(strings.ToLower(strings.TrimSpace(s)))
	if c == "" {
		return DefaultClass, true
	}
	return c, slices.Contains(Classes, c)
}

// Grant is a hybrid organization's permission for one remote provider to run
// calls of the named workloads on data of the named classes.
type Grant struct {
	// ID names the grant in every receipt that it admitted.
	ID string `json:"id"`
	// Provider is the provider name an arm names: a family catalog's provider
	// ("openrouter", "anthropic") or a provider row's name ("do-ai").
	Provider  string     `json:"provider"`
	Workloads []Workload `json:"workloads"`
	Classes   []Class    `json:"classes"`
}

// Policy is an organization's placement.
type Policy struct {
	Mode Mode `json:"mode"`
	// Endpoints are the origins (scheme://host[:port]) the organization runs its
	// own calls on. Each must name a non-public host: loopback, a private or
	// link-local address, or a LAN or cluster name.
	Endpoints []string `json:"endpoints,omitempty"`
	// Grants open remote providers, in hybrid only.
	Grants []Grant `json:"grants,omitempty"`
	// Floor is the least sensitive data class a caller may label its call with: a
	// label below it is read as the floor, so any member or key cannot open a grant
	// written for public data by saying its data is public. "" is DefaultClass; an
	// org that trusts its callers' labels sets "public".
	Floor Class `json:"floor,omitempty"`
}

// ClassFor is the class a call labelled stated is held at: stated, or the floor
// when stated is less sensitive than it.
func (p Policy) ClassFor(stated Class) Class {
	floor := p.Floor
	if floor == "" {
		floor = DefaultClass
	}
	if slices.Index(Classes, stated) < slices.Index(Classes, floor) {
		return floor
	}
	return stated
}

// Parse reads a stored or submitted policy and puts it in its one form (Normal).
// An empty input is cloud.
func Parse(raw []byte) (Policy, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return Policy{Mode: Cloud}, nil
	}
	var p Policy
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return Policy{}, fmt.Errorf("placement: %w", err)
	}
	return p.Normal()
}

// Normal validates p and returns it in its one form: the mode spelled as Modes
// spell it, endpoints as lowercase origins with the port stated, every list sorted
// and without repeats. Two policies that say the same thing are equal, byte for
// byte, in Canonical.
func (p Policy) Normal() (Policy, error) {
	m, ok := ParseMode(string(p.Mode))
	if !ok {
		return Policy{}, fmt.Errorf("placement: mode %q is not one of cloud, hybrid, private, sovereign", p.Mode)
	}
	out := Policy{Mode: m}
	if p.Floor != "" {
		f, ok := ParseClass(string(p.Floor))
		if !ok {
			return Policy{}, fmt.Errorf("placement: floor %q is not a data class", p.Floor)
		}
		if f != DefaultClass {
			out.Floor = f
		}
	}
	for _, e := range p.Endpoints {
		o, err := Origin(e)
		if err != nil {
			return Policy{}, err
		}
		if err := local(o); err != nil {
			return Policy{}, err
		}
		out.Endpoints = append(out.Endpoints, o)
	}
	slices.Sort(out.Endpoints)
	out.Endpoints = slices.Compact(out.Endpoints)

	if len(p.Grants) > 0 && m != Hybrid {
		return Policy{}, fmt.Errorf("placement: grants open remote providers in hybrid only, and this policy is %s", m)
	}
	ids := map[string]bool{}
	for _, g := range p.Grants {
		n := Grant{ID: strings.TrimSpace(g.ID), Provider: strings.ToLower(strings.TrimSpace(g.Provider))}
		if n.ID == "" {
			return Policy{}, fmt.Errorf("placement: a grant needs an id")
		}
		if ids[n.ID] {
			return Policy{}, fmt.Errorf("placement: grant id %q is used twice", n.ID)
		}
		ids[n.ID] = true
		if n.Provider == "" {
			return Policy{}, fmt.Errorf("placement: grant %q names no provider", n.ID)
		}
		if len(g.Workloads) == 0 || len(g.Classes) == 0 {
			return Policy{}, fmt.Errorf("placement: grant %q must name its workloads and data classes", n.ID)
		}
		for _, w := range g.Workloads {
			w = Workload(strings.ToLower(strings.TrimSpace(string(w))))
			if !slices.Contains(Workloads, w) {
				return Policy{}, fmt.Errorf("placement: grant %q names workload %q", n.ID, w)
			}
			n.Workloads = append(n.Workloads, w)
		}
		for _, c := range g.Classes {
			c = Class(strings.ToLower(strings.TrimSpace(string(c))))
			if !slices.Contains(Classes, c) {
				return Policy{}, fmt.Errorf("placement: grant %q names data class %q", n.ID, c)
			}
			n.Classes = append(n.Classes, c)
		}
		slices.Sort(n.Workloads)
		n.Workloads = slices.Compact(n.Workloads)
		slices.Sort(n.Classes)
		n.Classes = slices.Compact(n.Classes)
		out.Grants = append(out.Grants, n)
	}
	slices.SortFunc(out.Grants, func(a, b Grant) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// Canonical is p's one byte form, from Normal. It is what Digest hashes.
func (p Policy) Canonical() ([]byte, error) {
	n, err := p.Normal()
	if err != nil {
		return nil, err
	}
	return json.Marshal(n)
}

// Digest is the sha256 of Canonical, hex: which policy a receipt was decided under.
func (p Policy) Digest() string {
	b, err := p.Canonical()
	if err != nil {
		return ""
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// Origin is the scheme://host:port an endpoint or base URL is reached at,
// lowercase, the port stated. A base URL's path is not part of it.
func Origin(endpoint string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("placement: %q is not an endpoint (scheme://host[:port])", endpoint)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("placement: %q is not http or https", endpoint)
	}
	if u.User != nil {
		return "", fmt.Errorf("placement: %q carries a credential", endpoint)
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return "", fmt.Errorf("placement: %q names no host", endpoint)
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[scheme]
	}
	return scheme + "://" + net.JoinHostPort(host, port), nil
}

// local refuses an origin whose host is public: naming a vendor's address as "local"
// is a refusal at the write, not a policy that quietly sends data to a vendor.
//
// NON-PUBLIC IS NOT OWNERSHIP. A cluster name or a private address is reachable
// only from inside a network, but in a shared cluster that network is the
// platform's, not the organization's: the check keeps vendors out of the list, and
// whoever writes the list (an org admin) answers for what each entry is.
func local(origin string) error {
	u, _ := url.Parse(origin)
	host := u.Hostname()
	if a, err := netip.ParseAddr(host); err == nil {
		a = a.Unmap()
		if a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() {
			return nil
		}
		return fmt.Errorf("placement: %s is a public address, not an endpoint of the organization's own", origin)
	}
	if host == "localhost" || !strings.Contains(host, ".") {
		return nil
	}
	for _, s := range []string{".localhost", ".local", ".internal", ".lan", ".home.arpa", ".svc", ".cluster.local"} {
		if strings.HasSuffix(host, s) {
			return nil
		}
	}
	return fmt.Errorf("placement: %s is a public name; list a loopback, private, LAN or cluster address", origin)
}

// Ask is the call a target is admitted for.
type Ask struct {
	Workload Workload
	Class    Class
}

// Target is one place a call's data would reach.
type Target struct {
	// Provider is the provider name the target is known by (a grant names it).
	Provider string
	// Endpoint is the base URL or origin the call is sent to; "" when nobody
	// states it, which outside cloud is a refusal. InProcess names this process.
	Endpoint string
	// Hop is a service between this module and the endpoint that executes the call
	// (the family service, the decision service): sovereign alone holds it to the
	// listed endpoints.
	Hop bool
}

// InProcess is the endpoint of a family engine linked into this process
// (plugin://). It is no network hop; its arms are still held to the policy.
const InProcess = "in-process"

// Verdict is one decision: whether the target is admitted and why.
type Verdict struct {
	Allowed bool
	// Reason is a code: cloud, hop, in-process, endpoint, grant, not-local,
	// unstated, no-grant.
	Reason string
	// Grant is the grant that admitted it, hybrid only.
	Grant string
}

// Admit is the one rule: whether p lets a call of ask reach t.
func (p Policy) Admit(ask Ask, t Target) Verdict {
	if p.Mode == Cloud || p.Mode == "" {
		return Verdict{Allowed: true, Reason: "cloud"}
	}
	if t.Endpoint == InProcess {
		return Verdict{Allowed: true, Reason: "in-process"}
	}
	if t.Hop && p.Mode != Sovereign {
		return Verdict{Allowed: true, Reason: "hop"}
	}
	if strings.TrimSpace(t.Endpoint) == "" {
		return Verdict{Reason: "unstated"}
	}
	if o, err := Origin(t.Endpoint); err == nil && slices.Contains(p.Endpoints, o) {
		return Verdict{Allowed: true, Reason: "endpoint"}
	}
	if p.Mode != Hybrid || t.Hop {
		return Verdict{Reason: "not-local"}
	}
	provider := strings.ToLower(strings.TrimSpace(t.Provider))
	for _, g := range p.Grants {
		if g.Provider == provider && slices.Contains(g.Workloads, ask.Workload) && slices.Contains(g.Classes, ask.Class) {
			return Verdict{Allowed: true, Reason: "grant", Grant: g.ID}
		}
	}
	return Verdict{Reason: "no-grant"}
}
