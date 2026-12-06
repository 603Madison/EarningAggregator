package engine

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// These tests run the client against sim, an in-memory stand-in for the
// engine's HTTP API served on a unix socket. It is written from the Docker and
// Podman API documentation: nothing here has been run against a real engine.

type simReq struct {
	Method, Path, RawQuery string
	Body                   []byte
}

func (r simReq) key() string { return r.Method + " " + r.Path }

type simResp struct {
	status int
	body   string
}

type simContainer struct {
	id, name  string
	create    map[string]any
	labels    map[string]string
	running   bool
	startedAt string
	exitCode  int
}

type simNetwork struct {
	subnet string
	labels map[string]string
}

const simNever = "0001-01-01T00:00:00Z"

type sim struct {
	t *testing.T

	mu         sync.Mutex
	podman     bool
	pingFail   bool
	networks   map[string]*simNetwork
	containers map[string]*simContainer
	logs       map[string][]byte
	overrides  map[string]simResp
	reqs       []simReq
}

// newSim starts a sim on a unix socket and returns a client for it.
func newSim(t *testing.T, podman bool) (*sim, *Docker) {
	t.Helper()
	s := &sim{
		t: t, podman: podman,
		networks:   map[string]*simNetwork{},
		containers: map[string]*simContainer{},
		logs:       map[string][]byte{},
		overrides:  map[string]simResp{},
	}
	sock := filepath.Join(t.TempDir(), "e.sock")
	if len(sock) > 100 {
		t.Fatalf("socket path too long for a unix socket: %s", sock)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(s)
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return s, NewDocker(sock)
}

// respond makes "METHOD /path" answer with status and body.
func (s *sim) respond(key string, status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.overrides[key] = simResp{status, body}
}

// unrespond removes an override set with respond.
func (s *sim) unrespond(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.overrides, key)
}

func (s *sim) setPingFail(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pingFail = v
}

func (s *sim) addNetwork(name, subnet string, labels map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.networks[name] = &simNetwork{subnet: subnet, labels: labels}
}

func (s *sim) addContainer(name string, labels map[string]string, running bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.containers[name] = &simContainer{id: "id-" + name, name: name, labels: labels, running: running, startedAt: simNever}
}

func (s *sim) setExit(name string, code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.containers[name].exitCode = code
}

func (s *sim) setRunning(name string, running bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.containers[name].running = running
}

func (s *sim) hasNetwork(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.networks[name]
	return ok
}

func (s *sim) networkCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.networks)
}

func (s *sim) setLogs(name string, b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs[name] = b
}

func (s *sim) container(name string) *simContainer {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.containers[name]
	if c == nil {
		return nil
	}
	cp := *c
	return &cp
}

// requests returns the requests made so far, then forgets them.
func (s *sim) takeRequests() []simReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.reqs
	s.reqs = nil
	return r
}

// seq is takeRequests as "METHOD /path" strings.
func (s *sim) seq() []string {
	var out []string
	for _, r := range s.takeRequests() {
		out = append(out, r.key())
	}
	return out
}

func (s *sim) find(reqs []simReq, key string) []simReq {
	var out []simReq
	for _, r := range reqs {
		if r.key() == key {
			out = append(out, r)
		}
	}
	return out
}

func (s *sim) lookup(ref string) *simContainer {
	if c, ok := s.containers[ref]; ok {
		return c
	}
	for _, c := range s.containers {
		if c.id == ref {
			return c
		}
	}
	return nil
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	switch b := body.(type) {
	case nil:
	case string:
		_, _ = io.WriteString(w, b)
	case []byte:
		_, _ = w.Write(b)
	default:
		_ = json.NewEncoder(w).Encode(b)
	}
}

func notFound(w http.ResponseWriter, what string) {
	reply(w, http.StatusNotFound, map[string]string{"message": "no such " + what})
}

// matches applies a Docker "filters" query parameter (label filters only).
func matchesLabels(filters string, labels map[string]string) bool {
	if filters == "" {
		return true
	}
	var f map[string][]string
	if err := json.Unmarshal([]byte(filters), &f); err != nil {
		return false
	}
	for _, l := range f["label"] {
		k, v, hasV := strings.Cut(l, "=")
		got, ok := labels[k]
		if !ok || (hasV && got != v) {
			return false
		}
	}
	return true
}

func (s *sim) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	req := simReq{Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery, Body: body}
	s.reqs = append(s.reqs, req)
	key := req.key()
	q := r.URL.Query()

	if o, ok := s.overrides[key]; ok {
		reply(w, o.status, o.body)
		return
	}
	seg := strings.Split(strings.Trim(r.URL.Path, "/"), "/")

	switch {
	case key == "GET /libpod/_ping":
		if s.pingFail {
			panic(http.ErrAbortHandler)
		}
		if s.podman {
			reply(w, 200, "OK")
		} else {
			notFound(w, "route")
		}
	case key == "POST /libpod/networks/create":
		if !s.podman {
			notFound(w, "route")
			return
		}
		var b struct {
			Name    string            `json:"name"`
			Labels  map[string]string `json:"labels"`
			Subnets []struct {
				Subnet string `json:"subnet"`
			} `json:"subnets"`
		}
		_ = json.Unmarshal(body, &b)
		s.networks[b.Name] = &simNetwork{subnet: b.Subnets[0].Subnet, labels: b.Labels}
		reply(w, 200, map[string]string{"name": b.Name})
	case key == "POST /v1.41/networks/create":
		var b struct {
			Name   string
			Labels map[string]string
			IPAM   struct{ Config []struct{ Subnet string } }
		}
		_ = json.Unmarshal(body, &b)
		s.networks[b.Name] = &simNetwork{subnet: b.IPAM.Config[0].Subnet, labels: b.Labels}
		reply(w, 201, map[string]string{"Id": "net-" + b.Name})
	case key == "GET /v1.41/networks":
		out := []map[string]any{}
		for name, n := range s.networks {
			if matchesLabels(q.Get("filters"), n.labels) {
				out = append(out, map[string]any{"Name": name, "Labels": n.labels})
			}
		}
		reply(w, 200, out)
	case len(seg) == 3 && seg[0] == "v1.41" && seg[1] == "networks":
		n := s.networks[seg[2]]
		switch {
		case n == nil:
			notFound(w, "network")
		case r.Method == "GET":
			reply(w, 200, map[string]any{
				"Name": seg[2], "Labels": n.labels,
				"IPAM": map[string]any{"Driver": "default", "Config": []map[string]string{{"Subnet": n.subnet, "Gateway": "x"}}},
			})
		case r.Method == "DELETE":
			delete(s.networks, seg[2])
			reply(w, 204, nil)
		}
	case key == "POST /v1.41/containers/create":
		name := q.Get("name")
		if _, ok := s.containers[name]; ok {
			reply(w, 409, map[string]string{"message": "name in use"})
			return
		}
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		labels := map[string]string{}
		for k, v := range m["Labels"].(map[string]any) {
			labels[k] = v.(string)
		}
		s.containers[name] = &simContainer{id: "id-" + name, name: name, create: m, labels: labels, startedAt: simNever}
		reply(w, 201, map[string]string{"Id": "id-" + name})
	case key == "GET /v1.41/containers/json":
		out := []map[string]any{}
		for _, c := range s.containers {
			if q.Get("all") != "true" && !c.running {
				continue
			}
			if matchesLabels(q.Get("filters"), c.labels) {
				out = append(out, map[string]any{"Id": c.id, "Names": []string{"/" + c.name}})
			}
		}
		reply(w, 200, out)
	case len(seg) == 3 && seg[0] == "v1.41" && seg[1] == "containers" && r.Method == "DELETE":
		c := s.lookup(seg[2])
		if c == nil {
			notFound(w, "container")
			return
		}
		if c.running && q.Get("force") != "true" {
			reply(w, 409, map[string]string{"message": "running"})
			return
		}
		delete(s.containers, c.name)
		reply(w, 204, nil)
	case len(seg) == 4 && seg[0] == "v1.41" && seg[1] == "containers":
		c := s.lookup(seg[2])
		if c == nil {
			notFound(w, "container")
			return
		}
		switch {
		case seg[3] == "json" && r.Method == "GET":
			reply(w, 200, map[string]any{
				"Id": c.id, "Name": "/" + c.name,
				"Config": map[string]any{"Labels": c.labels},
				"State":  map[string]any{"Running": c.running, "StartedAt": c.startedAt, "ExitCode": c.exitCode},
			})
		case seg[3] == "start" && r.Method == "POST":
			if c.running {
				reply(w, 304, nil)
				return
			}
			c.running, c.startedAt = true, "2026-12-06T10:00:00.123456789Z"
			reply(w, 204, nil)
		case seg[3] == "stop" && r.Method == "POST":
			if !c.running {
				reply(w, 304, nil)
				return
			}
			c.running = false
			reply(w, 204, nil)
		case seg[3] == "logs" && r.Method == "GET":
			reply(w, 200, s.logs[c.name])
		default:
			s.t.Errorf("sim: unexpected request %s", key)
			reply(w, 404, nil)
		}
	case key == "POST /v1.41/images/create":
		reply(w, 200, `{"status":"Pulling from library/x"}`+"\n"+`{"status":"Download complete"}`+"\n")
	default:
		s.t.Errorf("sim: unexpected request %s?%s", key, req.RawQuery)
		reply(w, 404, nil)
	}
}

func frame(stream byte, text string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(text)))
	return append(h, text...)
}

func addr(s string) netip.Addr { return netip.MustParseAddr(s) }

func testSpec() ContainerSpec {
	return ContainerSpec{
		Name:  "earn-1-hg",
		Image: "honeygain/honeygain:1.0",
		Args: []string{
			"-tou-accept", "-email", "a@b.example", "-pass", `p a "s" s`, "-device", "dev one",
		},
		Network:     "earn-net-1",
		DNS:         []netip.Addr{addr("1.1.1.1"), addr("9.9.9.9")},
		Labels:      map[string]string{"earnings.connection": "1"},
		MemoryBytes: 128 << 20,
	}
}

func mustDecode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("request body is not JSON: %v: %s", err, b)
	}
	return m
}

// --- networks ---

func TestPodmanNetworkCreateUsesLibpodWithDNSOff(t *testing.T) {
	s, d := newSim(t, true)
	if err := d.EnsureNetwork(context.Background(), NetworkSpec{Name: "net1", Subnet: netip.MustParsePrefix("172.30.1.0/24")}); err != nil {
		t.Fatal(err)
	}
	reqs := s.takeRequests()
	if n := len(s.find(reqs, "POST /v1.41/networks/create")); n != 0 {
		t.Fatalf("compatible create used on Podman (%d calls)", n)
	}
	creates := s.find(reqs, "POST /libpod/networks/create")
	if len(creates) != 1 {
		t.Fatalf("libpod create calls = %d, want 1; requests: %v", len(creates), reqs)
	}
	m := mustDecode(t, creates[0].Body)
	if m["name"] != "net1" || m["driver"] != "bridge" {
		t.Errorf("name/driver = %v/%v", m["name"], m["driver"])
	}
	// The keys must be present and false, not merely absent.
	if v, ok := m["dns_enabled"]; !ok || v != false {
		t.Errorf("dns_enabled = %v (present %v), want false", v, ok)
	}
	if v, ok := m["ipv6_enabled"]; !ok || v != false {
		t.Errorf("ipv6_enabled = %v (present %v), want false", v, ok)
	}
	subnets, _ := m["subnets"].([]any)
	if len(subnets) != 1 || subnets[0].(map[string]any)["subnet"] != "172.30.1.0/24" {
		t.Errorf("subnets = %v", m["subnets"])
	}
	if labels, _ := m["labels"].(map[string]any); labels[LabelManaged] != "true" {
		t.Errorf("labels = %v, want %s=true", m["labels"], LabelManaged)
	}
}

func TestCompatibleNetworkCreateWhenNotPodman(t *testing.T) {
	s, d := newSim(t, false)
	if err := d.EnsureNetwork(context.Background(), NetworkSpec{Name: "net1", Subnet: netip.MustParsePrefix("172.30.1.0/24")}); err != nil {
		t.Fatal(err)
	}
	reqs := s.takeRequests()
	if n := len(s.find(reqs, "POST /libpod/networks/create")); n != 0 {
		t.Fatalf("libpod create used without Podman (%d calls)", n)
	}
	creates := s.find(reqs, "POST /v1.41/networks/create")
	if len(creates) != 1 {
		t.Fatalf("compatible create calls = %d, want 1; requests: %v", len(creates), reqs)
	}
	m := mustDecode(t, creates[0].Body)
	if m["Name"] != "net1" || m["Driver"] != "bridge" {
		t.Errorf("Name/Driver = %v/%v", m["Name"], m["Driver"])
	}
	if v, ok := m["EnableIPv6"]; !ok || v != false {
		t.Errorf("EnableIPv6 = %v (present %v), want false", v, ok)
	}
	ipam, _ := m["IPAM"].(map[string]any)
	cfg, _ := ipam["Config"].([]any)
	if len(cfg) != 1 || cfg[0].(map[string]any)["Subnet"] != "172.30.1.0/24" {
		t.Errorf("IPAM = %v", m["IPAM"])
	}
	if labels, _ := m["Labels"].(map[string]any); labels[LabelManaged] != "true" {
		t.Errorf("Labels = %v, want %s=true", m["Labels"], LabelManaged)
	}
}

func TestEnsureNetworkTwiceCreatesOnce(t *testing.T) {
	s, d := newSim(t, true)
	spec := NetworkSpec{Name: "net1", Subnet: netip.MustParsePrefix("172.30.1.0/24")}
	for i := 0; i < 2; i++ {
		if err := d.EnsureNetwork(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(s.find(s.takeRequests(), "POST /libpod/networks/create")); n != 1 {
		t.Fatalf("create calls = %d, want 1", n)
	}
}

func TestEnsureNetworkDifferentSubnetIsAnErrorAndChangesNothing(t *testing.T) {
	s, d := newSim(t, true)
	s.addNetwork("net1", "172.30.9.0/24", map[string]string{LabelManaged: "true"})
	err := d.EnsureNetwork(context.Background(), NetworkSpec{Name: "net1", Subnet: netip.MustParsePrefix("172.30.1.0/24")})
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"net1", "172.30.1.0/24", "172.30.9.0/24"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	for _, r := range s.takeRequests() {
		if r.Method != "GET" {
			t.Errorf("existing network was mutated: %s", r.key())
		}
	}
}

func TestEnsureNetworkRejectsBadSpec(t *testing.T) {
	_, d := newSim(t, true)
	for name, spec := range map[string]NetworkSpec{
		"no name":   {Subnet: netip.MustParsePrefix("172.30.1.0/24")},
		"no subnet": {Name: "n"},
		"ipv6":      {Name: "n", Subnet: netip.MustParsePrefix("fd00::/64")},
	} {
		if err := d.EnsureNetwork(context.Background(), spec); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestPodmanProbeIsCachedAndErrorsAreNotCached(t *testing.T) {
	s, d := newSim(t, true)
	ctx := context.Background()

	s.setPingFail(true)
	if err := d.EnsureNetwork(ctx, NetworkSpec{Name: "a", Subnet: netip.MustParsePrefix("172.30.1.0/24")}); err == nil {
		t.Fatal("a failing probe must be returned")
	}
	if s.networkCount() != 0 {
		t.Fatalf("network created despite failed probe")
	}
	s.setPingFail(false)
	s.takeRequests()

	for i, name := range []string{"a", "b", "c"} {
		spec := NetworkSpec{Name: name, Subnet: netip.MustParsePrefix("172.30." + string(rune('1'+i)) + ".0/24")}
		if err := d.EnsureNetwork(ctx, spec); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(s.find(s.takeRequests(), "GET /libpod/_ping")); n != 1 {
		t.Fatalf("probe calls = %d, want 1 for three networks", n)
	}
}

func TestPodmanProbeAnswersOtherThan200Or404AreErrorsAndNotCached(t *testing.T) {
	s, d := newSim(t, true)
	ctx := context.Background()
	spec := NetworkSpec{Name: "a", Subnet: netip.MustParsePrefix("172.30.1.0/24")}

	// A 5xx, 401 or 403 from the probe says nothing about the engine. Treating
	// it as "not Podman" would create the network with DNS on and never repair it.
	for _, status := range []int{500, 503, 401, 403} {
		s.respond("GET /libpod/_ping", status, `{"message":"try later"}`)
		err := d.EnsureNetwork(ctx, spec)
		if err == nil {
			t.Fatalf("probe answering %d must be an error", status)
		}
		if !strings.Contains(err.Error(), "/libpod/_ping") || !strings.Contains(err.Error(), strconv.Itoa(status)) {
			t.Errorf("error %q does not name the probe and status %d", err, status)
		}
		if s.networkCount() != 0 {
			t.Fatalf("a network was created after the probe answered %d", status)
		}
	}
	s.takeRequests()

	// Once the engine answers properly, the next call works, as Podman.
	s.unrespond("GET /libpod/_ping")
	if err := d.EnsureNetwork(ctx, spec); err != nil {
		t.Fatalf("after the probe recovered: %v", err)
	}
	reqs := s.takeRequests()
	if len(s.find(reqs, "GET /libpod/_ping")) != 1 || len(s.find(reqs, "POST /libpod/networks/create")) != 1 {
		t.Fatalf("expected one probe and a libpod create, got %v", reqs)
	}
	if len(s.find(reqs, "POST /v1.41/networks/create")) != 0 {
		t.Fatal("compatible create used after a failed probe")
	}
}

func TestPodmanProbe404IsAnAnswerAndIsCached(t *testing.T) {
	s, d := newSim(t, false)
	ctx := context.Background()
	for i, name := range []string{"a", "b"} {
		spec := NetworkSpec{Name: name, Subnet: netip.MustParsePrefix("172.30." + string(rune('1'+i)) + ".0/24")}
		if err := d.EnsureNetwork(ctx, spec); err != nil {
			t.Fatal(err)
		}
	}
	reqs := s.takeRequests()
	if n := len(s.find(reqs, "GET /libpod/_ping")); n != 1 {
		t.Fatalf("probe calls = %d, want 1", n)
	}
	if n := len(s.find(reqs, "POST /v1.41/networks/create")); n != 2 {
		t.Fatalf("compatible creates = %d, want 2", n)
	}
}

func TestListNetworksReturnsOnlyManagedSorted(t *testing.T) {
	s, d := newSim(t, true)
	ctx := context.Background()
	for _, name := range []string{"zz", "aa", "mm"} {
		if err := d.EnsureNetwork(ctx, NetworkSpec{Name: name, Subnet: netip.MustParsePrefix("172.30.1.0/24")}); err != nil {
			t.Fatal(err)
		}
	}
	s.addNetwork("podman", "10.88.0.0/16", nil)
	s.addNetwork("other", "10.99.0.0/16", map[string]string{"x": "y"})
	s.takeRequests()

	got, err := d.ListNetworks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"aa", "mm", "zz"}; !slices.Equal(got, want) {
		t.Fatalf("ListNetworks = %v, want %v", got, want)
	}
	lists := s.find(s.takeRequests(), "GET /v1.41/networks")
	if len(lists) != 1 {
		t.Fatalf("list calls = %d", len(lists))
	}
	if f := queryOf(t, lists[0])["filters"]; f != `{"label":["earnings.managed=true"]}` {
		t.Errorf("filters = %q", f)
	}
}

func TestListNetworksIgnoresUnmanagedEvenIfTheEngineIgnoresTheFilter(t *testing.T) {
	s, d := newSim(t, true)
	s.addNetwork("podman", "10.88.0.0/16", nil)
	s.addNetwork("ours", "10.89.0.0/16", map[string]string{LabelManaged: "true"})
	s.respond("GET /v1.41/networks", 200, `[{"Name":"podman","Labels":null},{"Name":"ours","Labels":{"earnings.managed":"true"}}]`)
	got, err := d.ListNetworks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"ours"}; !slices.Equal(got, want) {
		t.Fatalf("ListNetworks = %v, want %v", got, want)
	}
}

func TestRemoveNetwork(t *testing.T) {
	s, d := newSim(t, true)
	ctx := context.Background()
	s.addNetwork("n1", "10.1.0.0/24", map[string]string{LabelManaged: "true"})
	if err := d.RemoveNetwork(ctx, "n1"); err != nil {
		t.Fatal(err)
	}
	if s.hasNetwork("n1") {
		t.Fatal("network still there")
	}
	if err := d.RemoveNetwork(ctx, "n1"); err != nil {
		t.Fatalf("removing a missing network: %v", err)
	}
}

// --- containers ---

func queryOf(t *testing.T, r simReq) map[string]string {
	t.Helper()
	vals, err := url.ParseQuery(r.RawQuery)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for k := range vals {
		out[k] = vals.Get(k)
	}
	return out
}

func TestEnsureContainerCreateBody(t *testing.T) {
	s, d := newSim(t, true)
	spec := testSpec()
	if err := d.EnsureContainer(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	reqs := s.takeRequests()
	var keys []string
	for _, r := range reqs {
		keys = append(keys, r.key())
	}
	wantSeq := []string{
		"GET /v1.41/containers/earn-1-hg/json",
		"POST /v1.41/containers/create",
		"POST /v1.41/containers/earn-1-hg/start",
	}
	if !slices.Equal(keys, wantSeq) {
		t.Fatalf("requests = %v, want %v", keys, wantSeq)
	}
	create := reqs[1]
	if got := queryOf(t, create)["name"]; got != "earn-1-hg" {
		t.Errorf("name query = %q", got)
	}
	m := mustDecode(t, create.Body)
	if m["Image"] != spec.Image {
		t.Errorf("Image = %v", m["Image"])
	}
	cmd, _ := m["Cmd"].([]any)
	if len(cmd) != len(spec.Args) {
		t.Fatalf("Cmd = %v, want %d elements", cmd, len(spec.Args))
	}
	for i, a := range spec.Args {
		if cmd[i] != a {
			t.Errorf("Cmd[%d] = %q, want %q (each argument stays its own element)", i, cmd[i], a)
		}
	}
	labels, _ := m["Labels"].(map[string]any)
	if labels["earnings.connection"] != "1" || labels[LabelManaged] != "true" {
		t.Errorf("Labels = %v", labels)
	}
	if h, _ := labels[LabelHash].(string); len(h) != 64 || h != specHash(spec) {
		t.Errorf("hash label = %q, want %q", h, specHash(spec))
	}
	hc, _ := m["HostConfig"].(map[string]any)
	if rp, _ := hc["RestartPolicy"].(map[string]any); rp["Name"] != "no" {
		t.Errorf("RestartPolicy = %v, want name \"no\"", hc["RestartPolicy"])
	}
	if !reflect.DeepEqual(hc["Dns"], []any{"1.1.1.1", "9.9.9.9"}) {
		t.Errorf("Dns = %v", hc["Dns"])
	}
	if hc["Memory"] != float64(128<<20) {
		t.Errorf("Memory = %v", hc["Memory"])
	}
	if hc["NetworkMode"] != "earn-net-1" {
		t.Errorf("NetworkMode = %v", hc["NetworkMode"])
	}
	if c := s.container("earn-1-hg"); c == nil || !c.running {
		t.Error("container was not started")
	}
	// The caller's label map is not touched.
	if _, ok := spec.Labels[LabelManaged]; ok || len(spec.Labels) != 1 {
		t.Errorf("caller labels were modified: %v", spec.Labels)
	}
}

func TestEnsureContainerSameSpecMakesNoCreateOrStart(t *testing.T) {
	s, d := newSim(t, true)
	ctx := context.Background()
	if err := d.EnsureContainer(ctx, testSpec()); err != nil {
		t.Fatal(err)
	}
	s.takeRequests()
	if err := d.EnsureContainer(ctx, testSpec()); err != nil {
		t.Fatal(err)
	}
	if got, want := s.seq(), []string{"GET /v1.41/containers/earn-1-hg/json"}; !slices.Equal(got, want) {
		t.Fatalf("requests = %v, want only the inspect %v", got, want)
	}
}

func TestEnsureContainerStartsAStoppedContainerWithoutRecreating(t *testing.T) {
	s, d := newSim(t, true)
	ctx := context.Background()
	if err := d.EnsureContainer(ctx, testSpec()); err != nil {
		t.Fatal(err)
	}
	s.setRunning("earn-1-hg", false)
	s.takeRequests()
	if err := d.EnsureContainer(ctx, testSpec()); err != nil {
		t.Fatal(err)
	}
	want := []string{"GET /v1.41/containers/earn-1-hg/json", "POST /v1.41/containers/earn-1-hg/start"}
	if got := s.seq(); !slices.Equal(got, want) {
		t.Fatalf("requests = %v, want %v", got, want)
	}
	if c := s.container("earn-1-hg"); !c.running {
		t.Error("not running")
	}
}

func TestStartAnswering304IsSuccess(t *testing.T) {
	s, d := newSim(t, true)
	ctx := context.Background()
	if err := d.EnsureContainer(ctx, testSpec()); err != nil {
		t.Fatal(err)
	}
	s.setRunning("earn-1-hg", false)
	s.respond("POST /v1.41/containers/earn-1-hg/start", 304, "")
	if err := d.EnsureContainer(ctx, testSpec()); err != nil {
		t.Fatalf("304 on start must be success: %v", err)
	}
}

func TestEnsureContainerDifferentSpecRecreates(t *testing.T) {
	s, d := newSim(t, true)
	ctx := context.Background()
	if err := d.EnsureContainer(ctx, testSpec()); err != nil {
		t.Fatal(err)
	}
	s.takeRequests()

	changed := testSpec()
	changed.Args = append(slices.Clone(changed.Args), "-extra")
	if err := d.EnsureContainer(ctx, changed); err != nil {
		t.Fatal(err)
	}
	reqs := s.takeRequests()
	var keys []string
	for _, r := range reqs {
		keys = append(keys, r.key())
	}
	want := []string{
		"GET /v1.41/containers/earn-1-hg/json",
		"POST /v1.41/containers/earn-1-hg/stop",
		"DELETE /v1.41/containers/earn-1-hg",
		"POST /v1.41/containers/create",
		"POST /v1.41/containers/earn-1-hg/start",
	}
	if !slices.Equal(keys, want) {
		t.Fatalf("requests = %v, want %v", keys, want)
	}
	c := s.container("earn-1-hg")
	if !c.running || c.labels[LabelHash] != specHash(changed) {
		t.Errorf("recreated container: running=%v hash=%q, want hash %q", c.running, c.labels[LabelHash], specHash(changed))
	}
	cmd, _ := c.create["Cmd"].([]any)
	if len(cmd) != len(changed.Args) || cmd[len(cmd)-1] != "-extra" {
		t.Errorf("recreated with Cmd %v", cmd)
	}
}

func TestEnsureContainerRefusesAContainerItDoesNotManage(t *testing.T) {
	for name, labels := range map[string]map[string]string{
		"no labels":       nil,
		"other labels":    {"app": "someone-else"},
		"managed false":   {LabelManaged: "false"},
		"hash but no tag": {LabelHash: specHash(testSpec())},
	} {
		t.Run(name, func(t *testing.T) {
			s, d := newSim(t, true)
			spec := testSpec()
			s.addContainer(spec.Name, labels, true)
			s.takeRequests()

			err := d.EnsureContainer(context.Background(), spec)
			if err == nil {
				t.Fatal("expected an error: the container is not ours")
			}
			for _, want := range []string{spec.Name, "not managed"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
			if got, want := s.seq(), []string{"GET /v1.41/containers/earn-1-hg/json"}; !slices.Equal(got, want) {
				t.Fatalf("requests = %v, want only the inspect (no stop, delete, create or start)", got)
			}
			if c := s.container(spec.Name); c == nil || !c.running {
				t.Fatalf("the foreign container was disturbed: %+v", c)
			}
		})
	}
}

func TestEnsureContainerRefusesAnEmptyNetworkWithoutCallingTheEngine(t *testing.T) {
	s, d := newSim(t, true)
	spec := testSpec()
	spec.Network = ""
	err := d.EnsureContainer(context.Background(), spec)
	if err == nil || !strings.Contains(err.Error(), "network") {
		t.Fatalf("err = %v, want one about the missing network", err)
	}
	if reqs := s.takeRequests(); len(reqs) != 0 {
		t.Fatalf("the engine was called: %v", reqs)
	}
}

func TestStopAndRemoveRequests(t *testing.T) {
	s, d := newSim(t, true)
	ctx := context.Background()
	if err := d.EnsureContainer(ctx, testSpec()); err != nil {
		t.Fatal(err)
	}
	s.takeRequests()

	if err := d.StopContainer(ctx, "earn-1-hg"); err != nil {
		t.Fatal(err)
	}
	if err := d.StopContainer(ctx, "earn-1-hg"); err != nil { // already stopped: 304
		t.Fatalf("stopping a stopped container: %v", err)
	}
	if err := d.RemoveContainer(ctx, "earn-1-hg"); err != nil {
		t.Fatal(err)
	}
	reqs := s.takeRequests()
	if len(reqs) != 3 {
		t.Fatalf("requests = %v", reqs)
	}
	if reqs[0].key() != "POST /v1.41/containers/earn-1-hg/stop" || queryOf(t, reqs[0])["t"] != "10" {
		t.Errorf("stop request = %s?%s", reqs[0].key(), reqs[0].RawQuery)
	}
	if reqs[2].key() != "DELETE /v1.41/containers/earn-1-hg" || queryOf(t, reqs[2])["force"] != "true" {
		t.Errorf("remove request = %s?%s", reqs[2].key(), reqs[2].RawQuery)
	}
	if s.container("earn-1-hg") != nil {
		t.Error("container still there")
	}
}

func TestStopAndRemoveOfAMissingContainerAreSuccess(t *testing.T) {
	_, d := newSim(t, true)
	ctx := context.Background()
	if err := d.StopContainer(ctx, "ghost"); err != nil {
		t.Errorf("StopContainer: %v", err)
	}
	if err := d.RemoveContainer(ctx, "ghost"); err != nil {
		t.Errorf("RemoveContainer: %v", err)
	}
}

func TestContainerNameIsEscapedInThePath(t *testing.T) {
	s, d := newSim(t, true)
	if err := d.StopContainer(context.Background(), "a b?x=1&y"); err != nil {
		t.Fatal(err)
	}
	reqs := s.takeRequests()
	if len(reqs) != 1 || reqs[0].Path != "/v1.41/containers/a b?x=1&y/stop" || reqs[0].RawQuery != "t=10" {
		t.Fatalf("request = %+v", reqs)
	}
}

func TestFailedCreateErrorNeverContainsTheArgs(t *testing.T) {
	s, d := newSim(t, true)
	const secret = "hunter2-S3CR3T"
	spec := testSpec()
	spec.Args = append(spec.Args, "-pass", secret)
	s.respond("POST /v1.41/containers/create", 500, `{"message":"no space left on device"}`)

	err := d.EnsureContainer(context.Background(), spec)
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks a secret: %v", err)
	}
	for _, want := range []string{"POST", "/v1.41/containers/create", "500", "no space left on device"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}

func TestFailedStartErrorNeverContainsTheArgs(t *testing.T) {
	s, d := newSim(t, true)
	const secret = "hunter2-S3CR3T"
	spec := testSpec()
	spec.Args = append(spec.Args, "-pass", secret)
	s.respond("POST /v1.41/containers/earn-1-hg/start", 500, `{"message":"cannot start"}`)
	err := d.EnsureContainer(context.Background(), spec)
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("err = %v", err)
	}
}

func TestErrorKeepsAtMost200BytesOfTheEngineResponse(t *testing.T) {
	s, d := newSim(t, true)
	s.respond("DELETE /v1.41/containers/c", 500, strings.Repeat("Z", 1000))
	err := d.RemoveContainer(context.Background(), "c")
	if err == nil {
		t.Fatal("expected an error")
	}
	if n := strings.Count(err.Error(), "Z"); n != 200 {
		t.Fatalf("error holds %d bytes of the response, want 200: %.400s", n, err)
	}
}

func TestListContainersReturnsManagedWithState(t *testing.T) {
	s, d := newSim(t, true)
	ctx := context.Background()
	a, b := testSpec(), testSpec()
	b.Name = "earn-2-hg"
	for _, sp := range []ContainerSpec{b, a} {
		if err := d.EnsureContainer(ctx, sp); err != nil {
			t.Fatal(err)
		}
	}
	s.setRunning("earn-2-hg", false)
	s.setExit("earn-2-hg", 137)
	s.addContainer("foreign", map[string]string{"app": "other"}, true)
	s.addContainer("bare", nil, true)
	s.takeRequests()

	got, err := d.ListContainers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("ListContainers = %+v, want the 2 managed containers", got)
	}
	if got[0].Name != "earn-1-hg" || got[1].Name != "earn-2-hg" {
		t.Fatalf("names (no slash, sorted) = %q, %q", got[0].Name, got[1].Name)
	}
	if !got[0].Running || got[0].StartedAt.IsZero() || got[0].ExitCode != 0 {
		t.Errorf("running one: %+v", got[0])
	}
	if got[0].StartedAt.Year() != 2026 || got[0].StartedAt.Nanosecond() != 123456789 {
		t.Errorf("StartedAt = %v", got[0].StartedAt)
	}
	if got[1].Running || got[1].ExitCode != 137 {
		t.Errorf("stopped one: %+v", got[1])
	}
	if got[0].Labels[LabelManaged] != "true" || got[0].Labels[LabelHash] != specHash(a) || got[0].Labels["earnings.connection"] != "1" {
		t.Errorf("labels = %v", got[0].Labels)
	}

	lists := s.find(s.takeRequests(), "GET /v1.41/containers/json")
	if len(lists) != 1 {
		t.Fatalf("list calls = %d", len(lists))
	}
	q := queryOf(t, lists[0])
	if q["all"] != "true" || q["filters"] != `{"label":["earnings.managed=true"]}` {
		t.Errorf("list query = %v", q)
	}
}

func TestListContainersNeverStartedHasZeroStartedAt(t *testing.T) {
	s, d := newSim(t, true)
	s.addContainer("fresh", map[string]string{LabelManaged: "true"}, false)
	got, err := d.ListContainers(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if !got[0].StartedAt.IsZero() {
		t.Errorf("StartedAt = %v, want the zero time", got[0].StartedAt)
	}
}

func TestListContainersSkipsOnesRemovedMeanwhileAndEngineIgnoringTheFilter(t *testing.T) {
	s, d := newSim(t, true)
	s.addContainer("ours", map[string]string{LabelManaged: "true"}, true)
	s.addContainer("theirs", map[string]string{"a": "b"}, true)
	s.respond("GET /v1.41/containers/json", 200,
		`[{"Id":"id-ours","Names":["/ours"]},{"Id":"id-gone","Names":["/gone"]},{"Id":"id-theirs","Names":["/theirs"]}]`)
	got, err := d.ListContainers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "ours" {
		t.Fatalf("got %+v, want only ours", got)
	}
}

// --- logs ---

func TestLogsDemultiplexesStdoutAndStderrInOrder(t *testing.T) {
	s, d := newSim(t, true)
	s.addContainer("c1", nil, true)
	var body []byte
	body = append(body, frame(1, "out one\n")...)
	body = append(body, frame(2, "err one\n")...)
	body = append(body, frame(1, "out two\nout three\n")...)
	body = append(body, frame(1, "")...) // an empty frame is harmless
	s.setLogs("c1", body)
	s.takeRequests()

	got, err := d.Logs(context.Background(), "c1", 50)
	if err != nil {
		t.Fatal(err)
	}
	if want := "out one\nerr one\nout two\nout three\n"; got != want {
		t.Fatalf("Logs = %q, want %q", got, want)
	}
	reqs := s.takeRequests()
	if len(reqs) != 1 || reqs[0].key() != "GET /v1.41/containers/c1/logs" {
		t.Fatalf("requests = %+v", reqs)
	}
	q := queryOf(t, reqs[0])
	if q["stdout"] != "1" || q["stderr"] != "1" || q["tail"] != "50" {
		t.Errorf("query = %v", q)
	}
}

func TestLogsWithNoTailAsksForAll(t *testing.T) {
	s, d := newSim(t, true)
	s.addContainer("c1", nil, true)
	if _, err := d.Logs(context.Background(), "c1", 0); err != nil {
		t.Fatal(err)
	}
	if q := queryOf(t, s.takeRequests()[0]); q["tail"] != "all" {
		t.Errorf("tail = %q, want all", q["tail"])
	}
}

func TestLogsKeepsWhatArrivedOfATruncatedStream(t *testing.T) {
	s, d := newSim(t, true)
	s.addContainer("c1", nil, true)
	body := append(frame(1, "complete\n"), frame(2, "cut off here\n")...)
	s.setLogs("c1", body[:len(body)-5])
	got, err := d.Logs(context.Background(), "c1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if got != "complete\ncut off " {
		t.Fatalf("Logs = %q", got)
	}
}

func TestLogsOfAMissingContainerSaysSo(t *testing.T) {
	_, d := newSim(t, true)
	_, err := d.Logs(context.Background(), "ghost", 10)
	if err == nil || !strings.Contains(err.Error(), "not found") || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("err = %v, want one saying ghost was not found", err)
	}
}

// --- images ---

func TestPullImage(t *testing.T) {
	s, d := newSim(t, true)
	if err := d.PullImage(context.Background(), "docker.io/honeygain/honeygain:1.0"); err != nil {
		t.Fatal(err)
	}
	reqs := s.takeRequests()
	if len(reqs) != 1 || reqs[0].key() != "POST /v1.41/images/create" {
		t.Fatalf("requests = %+v", reqs)
	}
	if got := queryOf(t, reqs[0])["fromImage"]; got != "docker.io/honeygain/honeygain:1.0" {
		t.Errorf("fromImage = %q", got)
	}
}

func TestPullImageReportsAnErrorInsideTheStream(t *testing.T) {
	s, d := newSim(t, true)
	s.respond("POST /v1.41/images/create", 200,
		`{"status":"Pulling"}`+"\n"+`{"errorDetail":{"message":"manifest unknown"},"error":"manifest unknown"}`+"\n")
	err := d.PullImage(context.Background(), "x/y:z")
	if err == nil || !strings.Contains(err.Error(), "manifest unknown") || !strings.Contains(err.Error(), "x/y:z") {
		t.Fatalf("err = %v", err)
	}
}

func TestPullImageReportsAFailedStatus(t *testing.T) {
	s, d := newSim(t, true)
	s.respond("POST /v1.41/images/create", 404, `{"message":"image not found"}`)
	err := d.PullImage(context.Background(), "x/y:z")
	if err == nil || !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "image not found") {
		t.Fatalf("err = %v", err)
	}
}

// --- transport ---

func TestCancelledContextStopsACall(t *testing.T) {
	_, d := newSim(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := d.RemoveContainer(ctx, "x")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestUnreachableSocketIsAnErrorNamingTheCall(t *testing.T) {
	d := NewDocker(filepath.Join(t.TempDir(), "none.sock"))
	err := d.StopContainer(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "POST") || !strings.Contains(err.Error(), "/v1.41/containers/x/stop") {
		t.Fatalf("err = %v", err)
	}
}

// --- hash ---

func TestSpecHash(t *testing.T) {
	a := testSpec()
	h := specHash(a)
	if len(h) != 64 {
		t.Fatalf("hash %q is not hex sha256", h)
	}
	if specHash(testSpec()) != h {
		t.Error("hash is not deterministic")
	}
	b := testSpec()
	b.Labels = map[string]string{"z": "1", "a": "2", "m": "3"}
	c := testSpec()
	c.Labels = map[string]string{"m": "3", "a": "2", "z": "1"}
	if specHash(b) != specHash(c) {
		t.Error("hash depends on map order")
	}
	for name, mutate := range map[string]func(*ContainerSpec){
		"name":    func(s *ContainerSpec) { s.Name = "other" },
		"image":   func(s *ContainerSpec) { s.Image += "x" },
		"args":    func(s *ContainerSpec) { s.Args = append(slices.Clone(s.Args), "x") },
		"arg":     func(s *ContainerSpec) { s.Args = slices.Clone(s.Args); s.Args[4] = "other" },
		"split":   func(s *ContainerSpec) { s.Args = []string{strings.Join(s.Args, " ")} },
		"network": func(s *ContainerSpec) { s.Network = "other" },
		"dns":     func(s *ContainerSpec) { s.DNS = s.DNS[:1] },
		"labels":  func(s *ContainerSpec) { s.Labels = map[string]string{"earnings.connection": "2"} },
		"memory":  func(s *ContainerSpec) { s.MemoryBytes++ },
	} {
		m := testSpec()
		mutate(&m)
		if specHash(m) == h {
			t.Errorf("changing %s does not change the hash", name)
		}
	}
	var nilSpec, emptySpec ContainerSpec
	emptySpec.Args, emptySpec.DNS, emptySpec.Labels = []string{}, []netip.Addr{}, map[string]string{}
	if specHash(nilSpec) != specHash(emptySpec) {
		t.Error("nil and empty collections must hash the same, or a container is recreated for nothing")
	}
}
