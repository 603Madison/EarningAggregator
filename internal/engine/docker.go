package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// apiPrefix is the Docker-compatible API version used for everything but
	// the Podman-only calls.
	apiPrefix = "/v1.41"

	dialTimeout = 5 * time.Second
	stopGrace   = 10 // seconds a container gets to stop before it is killed
	maxBody     = 16 << 20
	maxErrBody  = 200 // bytes of an engine response kept in an error
)

// Docker is an Engine backed by the container engine's unix socket. It speaks
// the Docker-compatible API (v1.41) that rootful Podman provides, and has not
// been tested against a real engine yet. It has no overall timeout, because
// image pulls are long: callers bound calls with the context. It is safe for
// concurrent use.
type Docker struct {
	client *http.Client

	mu     sync.Mutex
	probed bool
	podman bool
}

var _ Engine = (*Docker)(nil)

// NewDocker returns a client for the engine listening on socketPath.
func NewDocker(socketPath string) *Docker {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			dialer := net.Dialer{Timeout: dialTimeout}
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		MaxIdleConns:    4,
		IdleConnTimeout: 30 * time.Second,
	}
	return &Docker{client: &http.Client{Transport: tr}}
}

// --- HTTP layer ---

// send makes one request. The caller closes the response body. Errors name the
// method and path, never the request body, which may hold a provider password.
func (d *Docker) send(ctx context.Context, method, path string, query url.Values, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("engine: %s %s: encode request: %w", method, path, err)
		}
		rd = bytes.NewReader(b)
	}
	u := "http://engine" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, fmt.Errorf("engine: %s %s: %w", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the URL is already in the message
		}
		return nil, fmt.Errorf("engine: %s %s: %w", method, path, err)
	}
	return resp, nil
}

// do makes a request and returns the status and the (bounded) response body.
// A status not in ok is an error carrying the start of the engine's answer.
func (d *Docker) do(ctx context.Context, method, path string, query url.Values, body any, ok ...int) (int, []byte, error) {
	resp, err := d.send(ctx, method, path, query, body)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return 0, nil, fmt.Errorf("engine: %s %s: read response: %w", method, path, err)
	}
	if !slices.Contains(ok, resp.StatusCode) {
		return resp.StatusCode, b, statusError(method, path, resp.StatusCode, b)
	}
	return resp.StatusCode, b, nil
}

func statusError(method, path string, status int, body []byte) error {
	return fmt.Errorf("engine: %s %s: status %d: %s", method, path, status, snippet(body))
}

// snippet is the first maxErrBody bytes of an engine response, on one line.
func snippet(b []byte) string {
	if len(b) > maxErrBody {
		b = b[:maxErrBody]
	}
	s := strings.ToValidUTF8(string(b), "")
	s = strings.Map(func(r rune) rune {
		if r < ' ' {
			return ' '
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}

func esc(name string) string { return url.PathEscape(name) }

// isPodman probes once whether the engine is Podman and remembers the answer.
// GET /libpod/_ping answering 200 means Podman and 404 means it is not. Any
// other status (a 5xx, 401, 403) or a transport error says nothing about the
// engine: it is returned and not remembered, so the next call probes again.
func (d *Docker) isPodman(ctx context.Context) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.probed {
		return d.podman, nil
	}
	status, _, err := d.do(ctx, http.MethodGet, "/libpod/_ping", nil, nil, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return false, err
	}
	d.probed, d.podman = true, status == http.StatusOK
	return d.podman, nil
}

// --- networks ---

type networkInfo struct {
	Name   string
	Labels map[string]string
	IPAM   struct {
		Config []struct{ Subnet string }
	}
}

// EnsureNetwork implements Engine. An existing network is only inspected.
func (d *Docker) EnsureNetwork(ctx context.Context, spec NetworkSpec) error {
	if err := validateNetwork(spec); err != nil {
		return err
	}
	status, b, err := d.do(ctx, http.MethodGet, apiPrefix+"/networks/"+esc(spec.Name), nil, nil, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return err
	}
	if status == http.StatusOK {
		var info networkInfo
		if err := json.Unmarshal(b, &info); err != nil {
			return fmt.Errorf("engine: inspect network %s: %w", spec.Name, err)
		}
		var found []string
		for _, c := range info.IPAM.Config {
			if sameSubnet(spec.Subnet, c.Subnet) {
				return nil
			}
			found = append(found, c.Subnet)
		}
		if len(found) == 0 {
			found = []string{"none"}
		}
		return subnetConflict(spec.Name, spec.Subnet, found)
	}

	podman, err := d.isPodman(ctx)
	if err != nil {
		return err
	}
	labels := map[string]string{LabelManaged: "true"}
	subnet := spec.Subnet.String()
	if podman {
		// The compatible create call cannot turn DNS off, so Podman gets its own.
		type subnetJSON struct {
			Subnet string `json:"subnet"`
		}
		body := struct {
			Name        string            `json:"name"`
			Driver      string            `json:"driver"`
			DNSEnabled  bool              `json:"dns_enabled"`
			IPv6Enabled bool              `json:"ipv6_enabled"`
			Subnets     []subnetJSON      `json:"subnets"`
			Labels      map[string]string `json:"labels"`
		}{spec.Name, "bridge", false, false, []subnetJSON{{subnet}}, labels}
		_, _, err = d.do(ctx, http.MethodPost, "/libpod/networks/create", nil, body, http.StatusOK, http.StatusCreated)
		return err
	}
	type ipamConfig struct{ Subnet string }
	body := struct {
		Name       string
		Driver     string
		EnableIPv6 bool
		IPAM       struct {
			Driver string
			Config []ipamConfig
		}
		Labels map[string]string
	}{Name: spec.Name, Driver: "bridge", Labels: labels}
	body.IPAM.Driver = "default"
	body.IPAM.Config = []ipamConfig{{subnet}}
	_, _, err = d.do(ctx, http.MethodPost, apiPrefix+"/networks/create", nil, body, http.StatusCreated, http.StatusOK)
	return err
}

// RemoveNetwork implements Engine.
func (d *Docker) RemoveNetwork(ctx context.Context, name string) error {
	_, _, err := d.do(ctx, http.MethodDelete, apiPrefix+"/networks/"+esc(name), nil, nil,
		http.StatusNoContent, http.StatusOK, http.StatusNotFound)
	return err
}

// ListNetworks implements Engine.
func (d *Docker) ListNetworks(ctx context.Context) ([]string, error) {
	_, b, err := d.do(ctx, http.MethodGet, apiPrefix+"/networks", managedFilter(), nil, http.StatusOK)
	if err != nil {
		return nil, err
	}
	var items []networkInfo
	if err := json.Unmarshal(b, &items); err != nil {
		return nil, fmt.Errorf("engine: list networks: %w", err)
	}
	names := []string{}
	for _, n := range items {
		// The engine filters too; this keeps an engine that ignores the filter
		// from handing back networks that are not ours to remove.
		if n.Labels[LabelManaged] == "true" {
			names = append(names, n.Name)
		}
	}
	sort.Strings(names)
	return names, nil
}

func managedFilter() url.Values {
	f, _ := json.Marshal(map[string][]string{"label": {LabelManaged + "=true"}})
	return url.Values{"filters": {string(f)}}
}

// --- containers ---

type containerInfo struct {
	Name   string
	Config struct{ Labels map[string]string }
	State  struct {
		Running   bool
		StartedAt string
		ExitCode  int
	}
}

func (d *Docker) inspect(ctx context.Context, ref string) (info containerInfo, found bool, err error) {
	status, b, err := d.do(ctx, http.MethodGet, apiPrefix+"/containers/"+esc(ref)+"/json", nil, nil, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return info, false, err
	}
	if status == http.StatusNotFound {
		return info, false, nil
	}
	if err := json.Unmarshal(b, &info); err != nil {
		return info, false, fmt.Errorf("engine: inspect container %s: %w", ref, err)
	}
	return info, true, nil
}

// EnsureContainer implements Engine. It only ever replaces a container this
// service created: one with the same name but without earnings.managed=true is
// refused and left alone.
func (d *Docker) EnsureContainer(ctx context.Context, spec ContainerSpec) error {
	if err := validateContainer(spec); err != nil {
		return err
	}
	if err := d.ensureContainer(ctx, spec); err != nil {
		return fmt.Errorf("ensure container %s: %w", spec.Name, err)
	}
	return nil
}

func (d *Docker) ensureContainer(ctx context.Context, spec ContainerSpec) error {
	info, found, err := d.inspect(ctx, spec.Name)
	if err != nil {
		return err
	}
	if found {
		if info.Config.Labels[LabelManaged] != "true" {
			return fmt.Errorf("container %s is not managed by this app (no %s=true label); refusing to touch it", spec.Name, LabelManaged)
		}
		if info.Config.Labels[LabelHash] == specHash(spec) {
			if info.State.Running {
				return nil
			}
			return d.start(ctx, spec.Name)
		}
		// The spec changed: replace our container.
		if err := d.StopContainer(ctx, spec.Name); err != nil {
			return err
		}
		if err := d.RemoveContainer(ctx, spec.Name); err != nil {
			return err
		}
	}
	if err := d.create(ctx, spec); err != nil {
		return err
	}
	return d.start(ctx, spec.Name)
}

type createBody struct {
	Image      string
	Cmd        []string `json:",omitempty"`
	Labels     map[string]string
	HostConfig struct {
		NetworkMode   string
		Dns           []string `json:",omitempty"`
		Memory        int64
		RestartPolicy struct{ Name string }
	}
}

// create makes the container (not started). Args become Cmd as given, one array
// element each, so a password with spaces, quotes or a leading dash arrives as
// one intact argument. NetworkMode alone attaches the named network; a
// NetworkingConfig is not needed for that.
func (d *Docker) create(ctx context.Context, spec ContainerSpec) error {
	body := createBody{Image: spec.Image, Cmd: spec.Args, Labels: managedLabels(spec)}
	body.HostConfig.NetworkMode = spec.Network
	for _, a := range spec.DNS {
		body.HostConfig.Dns = append(body.HostConfig.Dns, a.String())
	}
	body.HostConfig.Memory = spec.MemoryBytes
	// A restart policy would bring a container back at boot, before the
	// routing rules exist; the reconciler starts containers itself.
	body.HostConfig.RestartPolicy.Name = "no"
	_, _, err := d.do(ctx, http.MethodPost, apiPrefix+"/containers/create", url.Values{"name": {spec.Name}}, body, http.StatusCreated)
	return err
}

func (d *Docker) start(ctx context.Context, name string) error {
	_, _, err := d.do(ctx, http.MethodPost, apiPrefix+"/containers/"+esc(name)+"/start", nil, nil,
		http.StatusNoContent, http.StatusNotModified)
	return err
}

// StopContainer implements Engine.
func (d *Docker) StopContainer(ctx context.Context, name string) error {
	_, _, err := d.do(ctx, http.MethodPost, apiPrefix+"/containers/"+esc(name)+"/stop",
		url.Values{"t": {strconv.Itoa(stopGrace)}}, nil,
		http.StatusNoContent, http.StatusNotModified, http.StatusNotFound)
	return err
}

// RemoveContainer implements Engine.
func (d *Docker) RemoveContainer(ctx context.Context, name string) error {
	_, _, err := d.do(ctx, http.MethodDelete, apiPrefix+"/containers/"+esc(name),
		url.Values{"force": {"true"}}, nil, http.StatusNoContent, http.StatusNotFound)
	return err
}

// ListContainers implements Engine.
func (d *Docker) ListContainers(ctx context.Context) ([]ContainerStatus, error) {
	q := managedFilter()
	q.Set("all", "true")
	_, b, err := d.do(ctx, http.MethodGet, apiPrefix+"/containers/json", q, nil, http.StatusOK)
	if err != nil {
		return nil, err
	}
	var items []struct {
		ID    string `json:"Id"`
		Names []string
	}
	if err := json.Unmarshal(b, &items); err != nil {
		return nil, fmt.Errorf("engine: list containers: %w", err)
	}
	out := []ContainerStatus{}
	for _, it := range items {
		ref := it.ID
		if ref == "" && len(it.Names) > 0 {
			ref = it.Names[0]
		}
		info, found, err := d.inspect(ctx, ref)
		if err != nil {
			return nil, err
		}
		// A container removed since the list is gone; one without our label
		// (an engine that ignored the filter) is not ours to report.
		if !found || info.Config.Labels[LabelManaged] != "true" {
			continue
		}
		name := strings.TrimPrefix(info.Name, "/")
		if name == "" && len(it.Names) > 0 {
			name = strings.TrimPrefix(it.Names[0], "/")
		}
		out = append(out, ContainerStatus{
			Name:      name,
			Running:   info.State.Running,
			StartedAt: parseTime(info.State.StartedAt),
			ExitCode:  info.State.ExitCode,
			Labels:    info.Config.Labels,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// parseTime reads an engine timestamp; "never" (0001-01-01...), empty and
// unreadable values are the zero time.
func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.IsZero() {
		return time.Time{}
	}
	return t.UTC()
}

// --- logs and images ---

// Logs implements Engine. The stream of a container without a TTY is
// multiplexed: each frame is an 8-byte header (stream type, three zero bytes,
// big-endian payload length) and the payload.
func (d *Docker) Logs(ctx context.Context, name string, tail int) (string, error) {
	t := "all"
	if tail > 0 {
		t = strconv.Itoa(tail)
	}
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {t}}
	status, b, err := d.do(ctx, http.MethodGet, apiPrefix+"/containers/"+esc(name)+"/logs", q, nil,
		http.StatusOK, http.StatusNotFound)
	if err != nil {
		return "", err
	}
	if status == http.StatusNotFound {
		return "", fmt.Errorf("engine: container %s not found", name)
	}
	return demux(b), nil
}

// demux joins the payloads of a multiplexed log stream, stdout and stderr in
// the order they arrived. A frame cut short by the end of the stream yields
// what arrived of it.
func demux(b []byte) string {
	var out strings.Builder
	for len(b) >= 8 {
		size := uint64(binary.BigEndian.Uint32(b[4:8]))
		b = b[8:]
		if size > uint64(len(b)) {
			size = uint64(len(b))
		}
		out.Write(b[:size])
		b = b[size:]
	}
	return out.String()
}

// PullImage implements Engine. The engine answers 200 and streams progress; a
// failed pull shows up as an "error" member in that stream, so it is read to
// the end.
func (d *Docker) PullImage(ctx context.Context, ref string) error {
	path := apiPrefix + "/images/create"
	resp, err := d.send(ctx, http.MethodPost, path, url.Values{"fromImage": {ref}}, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBody))
		return statusError(http.MethodPost, path, resp.StatusCode, b)
	}
	dec := json.NewDecoder(resp.Body)
	for {
		var msg struct{ Error string }
		if err := dec.Decode(&msg); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("engine: pull %s: read progress: %w", ref, err)
		}
		if msg.Error != "" {
			return fmt.Errorf("engine: pull %s: %s", ref, snippet([]byte(msg.Error)))
		}
	}
}
