// Copyright 2023-2025 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package object

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	datastore "github.com/hanzo-ds/go"
)

// warehouse is one server of a cluster whose tables have a copy on each of them.
type warehouse struct {
	conn   datastore.Conn
	addr   string
	config string
	cmd    *exec.Cmd
}

// warehouses starts n servers of this test's own, the first of which also keeps what
// the copies agree on, so it is the one not to stop.
func warehouses(t *testing.T, n int) []*warehouse {
	t.Helper()
	program, err := exec.LookPath("clickhouse")
	if err != nil {
		t.Skip("no warehouse server on this machine")
	}
	ports := freePorts(t, 2*n+2)
	keeper, raft := ports[2*n], ports[2*n+1]
	var copies strings.Builder
	for i := range n {
		fmt.Fprintf(&copies, "<replica><host>127.0.0.1</host><port>%d</port></replica>", ports[2*i])
	}
	servers := make([]*warehouse, n)
	for i := range n {
		dir := t.TempDir()
		config := fmt.Sprintf(`<clickhouse>
<logger><level>warning</level><log>%[1]s/log</log><errorlog>%[1]s/err</errorlog></logger>
<path>%[1]s/data/</path><tmp_path>%[1]s/tmp/</tmp_path>
<listen_host>127.0.0.1</listen_host><tcp_port>%[2]d</tcp_port>
<interserver_http_host>127.0.0.1</interserver_http_host><interserver_http_port>%[3]d</interserver_http_port>
<max_server_memory_usage>2000000000</max_server_memory_usage><mark_cache_size>50000000</mark_cache_size>
<users><default><password></password><networks><ip>127.0.0.1</ip></networks><profile>default</profile><quota>default</quota></default></users>
<profiles><default/></profiles><quotas><default/></quotas>
<macros><cluster>own</cluster><shard>01</shard><replica>c%[4]d</replica></macros>
<remote_servers><own><shard>%[5]s</shard></own></remote_servers>
<zookeeper><node><host>127.0.0.1</host><port>%[6]d</port></node></zookeeper>
`, dir, ports[2*i], ports[2*i+1], i, copies.String(), keeper)
		if i == 0 {
			config += fmt.Sprintf(`<keeper_server><tcp_port>%[2]d</tcp_port><server_id>1</server_id>
<coordination_settings><force_sync>false</force_sync></coordination_settings>
<log_storage_path>%[1]s/klog</log_storage_path><snapshot_storage_path>%[1]s/ksnap</snapshot_storage_path>
<raft_configuration><server><id>1</id><hostname>127.0.0.1</hostname><port>%[3]d</port></server></raft_configuration></keeper_server>
`, dir, keeper, raft)
		}
		w := &warehouse{addr: fmt.Sprintf("127.0.0.1:%d", ports[2*i]), config: filepath.Join(dir, "config.xml")}
		if err := os.WriteFile(w.config, []byte(config+"</clickhouse>\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if w.conn, err = datastore.Open(datastoreOptions(w.addr, "default", "default", "")); err != nil {
			t.Fatal(err)
		}
		servers[i] = w
		t.Cleanup(func() { _ = w.conn.Close(); w.stop() })
	}
	for _, w := range servers {
		w.start(t, program)
	}
	for _, w := range servers {
		w.wait(t)
	}
	return servers
}

func (w *warehouse) start(t *testing.T, program string) {
	t.Helper()
	w.cmd = exec.Command(program, "server", "--config-file="+w.config)
	w.cmd.Dir = filepath.Dir(w.config)
	// Its own group: the server may run under a watcher of its own, and both must end.
	w.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := w.cmd.Start(); err != nil {
		t.Fatal(err)
	}
}

func (w *warehouse) wait(t *testing.T) {
	t.Helper()
	var err error
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = w.conn.Ping(ctx)
		cancel()
		if err == nil {
			return
		}
	}
	t.Fatalf("the server does not answer: %v", err)
}

func (w *warehouse) stop() {
	if w.cmd == nil {
		return
	}
	_ = syscall.Kill(-w.cmd.Process.Pid, syscall.SIGKILL)
	_ = w.cmd.Wait()
	w.cmd = nil
}

func freePorts(t *testing.T, n int) []int {
	t.Helper()
	ports := make([]int, n)
	for i := range ports {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		ports[i] = l.Addr().(*net.TCPAddr).Port
	}
	return ports
}
