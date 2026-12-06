package engine

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Fake is an in-memory Engine for tests, with the same semantics as Docker:
// a network that exists with another subnet is an error, a changed spec
// recreates the container, stopping or removing what is not there succeeds, and
// only managed things are listed (everything the Fake creates is managed).
//
// It never records or logs a container's Args, which may hold a password.
type Fake struct {
	mu         sync.Mutex
	log        func(string)
	networks   map[string]NetworkSpec
	containers map[string]*fakeContainer
	logs       map[string]string
	fail       map[string]error
	calls      []string
}

type fakeContainer struct {
	spec      ContainerSpec
	hash      string
	running   bool
	startedAt time.Time
	exitCode  int
}

var _ Engine = (*Fake)(nil)

// NewFake returns an empty Fake. log (which may be nil) is called with
// "ensure-network <n>", "ensure-container <n>", "stop <n>",
// "remove-container <n>" and "remove-network <n>" for those calls. Replacing a
// container whose spec changed is part of one ensure-container.
func NewFake(log func(string)) *Fake {
	return &Fake{
		log:        log,
		networks:   map[string]NetworkSpec{},
		containers: map[string]*fakeContainer{},
		logs:       map[string]string{},
		fail:       map[string]error{},
	}
}

// enter records a call, logs its verb and returns the error armed with
// FailNext for method, if any (which it disarms). The log callback runs
// without the lock held.
func (f *Fake) enter(method, arg, verb string) error {
	f.mu.Lock()
	f.calls = append(f.calls, strings.TrimSpace(method+" "+arg))
	err := f.fail[method]
	delete(f.fail, method)
	log := f.log
	f.mu.Unlock()
	if log != nil && verb != "" {
		log(verb + " " + arg)
	}
	return err
}

// FailNext makes the next call to the Engine method named method (for example
// "EnsureContainer") return err without changing anything.
func (f *Fake) FailNext(method string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[method] = err
}

// Calls returns every Engine call so far, in order, as "Method argument"
// (the container, network or image name; "Logs name tail"). Container Args are
// never included.
func (f *Fake) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// SetLogs sets what Logs returns for the container name.
func (f *Fake) SetLogs(name, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs[name] = text
}

// SetRunning marks an existing container running or stopped, as if it had
// started or exited on its own. An unknown name is ignored.
func (f *Fake) SetRunning(name string, running bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[name]
	if c == nil {
		return
	}
	if running && !c.running {
		c.startedAt = time.Now().UTC()
	}
	c.running = running
}

// FakeContainer is what Containers reports for each container.
type FakeContainer struct {
	Name    string
	Spec    ContainerSpec
	Running bool
}

// Containers returns the containers that exist, sorted by name. The specs are
// copies.
func (f *Fake) Containers() []FakeContainer {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]FakeContainer, 0, len(f.containers))
	for name, c := range f.containers {
		out = append(out, FakeContainer{Name: name, Spec: cloneSpec(c.spec), Running: c.running})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Networks returns the networks that exist, sorted by name.
func (f *Fake) Networks() []NetworkSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]NetworkSpec, 0, len(f.networks))
	for _, n := range f.networks {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func cloneSpec(s ContainerSpec) ContainerSpec {
	s.Args = append([]string(nil), s.Args...)
	s.DNS = append([]netip.Addr(nil), s.DNS...)
	labels := make(map[string]string, len(s.Labels))
	for k, v := range s.Labels {
		labels[k] = v
	}
	s.Labels = labels
	return s
}

// EnsureNetwork implements Engine.
func (f *Fake) EnsureNetwork(_ context.Context, spec NetworkSpec) error {
	if err := f.enter("EnsureNetwork", spec.Name, "ensure-network"); err != nil {
		return err
	}
	if err := validateNetwork(spec); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if have, ok := f.networks[spec.Name]; ok {
		if have.Subnet.Masked() == spec.Subnet.Masked() {
			return nil
		}
		return subnetConflict(spec.Name, spec.Subnet, []string{have.Subnet.String()})
	}
	f.networks[spec.Name] = spec
	return nil
}

// RemoveNetwork implements Engine.
func (f *Fake) RemoveNetwork(_ context.Context, name string) error {
	if err := f.enter("RemoveNetwork", name, "remove-network"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.networks, name)
	return nil
}

// ListNetworks implements Engine.
func (f *Fake) ListNetworks(context.Context) ([]string, error) {
	if err := f.enter("ListNetworks", "", ""); err != nil {
		return nil, err
	}
	names := []string{}
	for _, n := range f.Networks() {
		names = append(names, n.Name)
	}
	return names, nil
}

// EnsureContainer implements Engine.
func (f *Fake) EnsureContainer(_ context.Context, spec ContainerSpec) error {
	if err := f.enter("EnsureContainer", spec.Name, "ensure-container"); err != nil {
		return err
	}
	if err := validateContainer(spec); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	hash := specHash(spec)
	c := f.containers[spec.Name]
	if c == nil || c.hash != hash {
		c = &fakeContainer{spec: cloneSpec(spec), hash: hash}
		f.containers[spec.Name] = c
	}
	if !c.running {
		c.running, c.startedAt = true, time.Now().UTC()
	}
	return nil
}

// StopContainer implements Engine.
func (f *Fake) StopContainer(_ context.Context, name string) error {
	if err := f.enter("StopContainer", name, "stop"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.containers[name]; c != nil {
		c.running = false
	}
	return nil
}

// RemoveContainer implements Engine.
func (f *Fake) RemoveContainer(_ context.Context, name string) error {
	if err := f.enter("RemoveContainer", name, "remove-container"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.containers, name)
	return nil
}

// ListContainers implements Engine.
func (f *Fake) ListContainers(context.Context) ([]ContainerStatus, error) {
	if err := f.enter("ListContainers", "", ""); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ContainerStatus, 0, len(f.containers))
	for name, c := range f.containers {
		out = append(out, ContainerStatus{
			Name:      name,
			Running:   c.running,
			StartedAt: c.startedAt,
			ExitCode:  c.exitCode,
			Labels:    managedLabels(c.spec),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Logs implements Engine: the text set with SetLogs (or "") for a container
// that exists, and a not-found error for one that does not.
func (f *Fake) Logs(_ context.Context, name string, tail int) (string, error) {
	if err := f.enter("Logs", name+" "+strconv.Itoa(tail), ""); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.containers[name]; !ok {
		return "", fmt.Errorf("engine: container %s not found", name)
	}
	return f.logs[name], nil
}

// PullImage implements Engine: it records the call and succeeds.
func (f *Fake) PullImage(_ context.Context, ref string) error {
	return f.enter("PullImage", ref, "")
}
