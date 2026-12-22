package controller

import (
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/identity"
	"github.com/mathlib-initiative/cuenca/go/internal/peer"
	"github.com/mathlib-initiative/cuenca/go/internal/policy"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

// File is the configuration file of the controller's program. It holds no
// secret and no project policy: the policy is its own file (PolicyFile, the
// typed project policy), and every key and token is in a file of its own.
type File struct {
	Config
	// PolicyFile is the typed project policy (policy.Load).
	PolicyFile string `json:"policy_file"`
	// Identity is the controller's key and certificate. The controller
	// calls the hosts and the cache service with it, and the private API
	// presents it.
	Identity servicetls.IdentityFiles `json:"identity"`
	// Trust is the trust file of the private API (servicetls.Entry). Its
	// roles are cache (the cache service), observer and admin (the
	// controller's own certificate). The program reads it
	// (servicetls.NewReceiver), not Load.
	Trust string `json:"trust"`
	// Machines lists the build machines. A machine's name is the one by
	// which the other machines know it as a worker host (their peers file).
	Machines   []MachineFile                    `json:"machines"`
	Topologies map[string]*hostservice.Topology `json:"topologies,omitempty"`
	// Credentials names the token files of the public principals.
	Credentials CredentialsFile `json:"credentials"`
	// CacheService is the cache service's export API, which answers client
	// cache exports of published requests. Absent, there is no export.
	CacheService *CacheServiceFile `json:"cache_service,omitempty"`
	// UpdatePin is the update pin of every machine. A machine that reports
	// another pin gets this one (HostMachine.Status) and takes no new work
	// until it runs it. Absent, the controller compares nothing.
	UpdatePin *hostservice.UpdatePin `json:"update_pin,omitempty"`
}

// CacheServiceFile reaches the cache service's export API: its loopback
// HTTPS URL and the cache service's certificate (PEM).
type CacheServiceFile struct {
	URL         string `json:"url"`
	Certificate string `json:"certificate"`
}

// MachineFile is one machine in the configuration file.
type MachineFile struct {
	peer.Roster
	Topology string `json:"topology,omitempty"`
	Name     string `json:"name"`
	// URL and Certificate (PEM) reach the machine's host service. The
	// controller has the role controller there: the control API and
	// PUT /v1/update.
	URL         string `json:"url"`
	Certificate string `json:"certificate"`
	// InstanceID is the machine's installation identity in the deployment
	// inventory. A machine without one gets no abandoned-outbox release.
	InstanceID string `json:"instance_id,omitempty"`
	// Drain stops new preparations, attempts and workers on the machine
	// (Controller.SetDrain). Only a draining, empty machine can leave the
	// configuration by a reload.
	Drain bool `json:"drain,omitempty"`
	// Head lets the machine prepare sources and run attempts
	// (MachineStatus.Head). The deployment sets it for its heads only.
	Head bool `json:"head,omitempty"`
}

// Drained names the machines of the configuration that drain.
func (file File) Drained() []string {
	var names []string
	for _, m := range file.Machines {
		if m.Drain {
			names = append(names, m.Name)
		}
	}
	return names
}

// FleetChange is what a reload changes in the fleet (Controller.ApplyFleet).
type FleetChange struct {
	Added     []Machine
	refreshed []Machine // Existing workers whose desired topology advanced.
	Draining  []string
	Removed   []string
}

// CredentialsFile names the secret files of the public API.
type CredentialsFile struct {
	// Principals maps a policy principal to its bearer token file. Every
	// token differs from every other one.
	Principals map[string]string `json:"principals"`
	// GitHubClientSecret is the GitHub App client secret, required exactly
	// when the policy enables the browser login.
	GitHubClientSecret string `json:"github_client_secret,omitempty"`
}

// The names of the internal principals; no policy principal may take one.
const (
	CachePublisherName = "cache-publisher"
	ObserverName       = "observer"
)

var instancePattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Loaded is a checked configuration with its credentials.
type Loaded struct {
	Config   Config
	Policy   policy.Policy
	Machines []Machine
	// Identity is the controller's key and certificate.
	Identity tls.Certificate
	// Publisher and Observer are the principals of the private API (API).
	Publisher   Principal
	Observer    *Principal
	Credentials identity.Credentials
	// ClientSecret is the GitHub App client secret, or empty.
	ClientSecret string
}

// ReadFile reads a configuration without constructing clients.
func ReadFile(path string) (File, error) {
	f, err := os.Open(path)
	if err != nil {
		return File{}, err
	}
	defer f.Close()
	var file File
	if err := buildcontext.Decode(f, &file); err != nil {
		return File{}, fmt.Errorf("%s: %w", path, err)
	}
	return file, nil
}

func readToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(b))
	if len(token) < 32 {
		return "", fmt.Errorf("the token in %s needs at least 32 characters", path)
	}
	return token, nil
}

// Load validates the configuration and the policy and reads the credentials.
func (file File) Load() (Loaded, error) {
	var l Loaded
	pol, err := policy.Load(file.PolicyFile)
	if err != nil {
		return l, err
	}
	l.Policy, l.Config = pol, file.Config
	if l.Config.Projects, l.Config.Priorities, err = ProjectsFromPolicy(pol); err != nil {
		return l, err
	}
	if err = l.Config.Validate(); err != nil {
		return l, err
	}
	if len(file.Machines) == 0 {
		return l, fmt.Errorf("machines are required")
	}
	if file.UpdatePin != nil {
		if err := file.UpdatePin.Validate(); err != nil {
			return l, err
		}
	}
	if l.Identity, err = file.Identity.Load(servicetls.ServiceController); err != nil {
		return l, fmt.Errorf("controller identity: %w", err)
	}
	slots := make(chan struct{}, 8)
	for audience, view := range file.Topologies {
		if audience == "" || !view.Valid() {
			return l, fmt.Errorf("invalid topology for %q", audience)
		}
	}
	for _, m := range file.Machines {
		if slices.ContainsFunc(l.Machines, func(other Machine) bool { return other.Name() == m.Name }) {
			return l, fmt.Errorf("duplicate machine %q", m.Name)
		}
		if m.InstanceID != "" && !instancePattern.MatchString(m.InstanceID) {
			return l, fmt.Errorf("machine %q: invalid instance_id", m.Name)
		}
		machine, err := NewHostMachine(m.Name, l.Identity, hostservice.Endpoint{URL: m.URL, Certificate: m.Certificate})
		if err != nil {
			return l, err
		}
		if m.Since < 0 || m.Through < 0 {
			return l, fmt.Errorf("machine %q: negative peer revision", m.Name)
		}
		machine.instance, machine.head, machine.roster = m.InstanceID, m.Head, m.Roster
		if m.Topology != "" {
			desired := file.Topologies[m.Topology]
			if m.Head || desired == nil || desired.Revision < m.Through {
				return l, fmt.Errorf("invalid topology assignment for %q", m.Name)
			}
			machine.topology = &delivery{desired: desired, slots: slots}
		} else if !m.Head && file.Topologies != nil {
			return l, fmt.Errorf("missing topology assignment for %q", m.Name)
		}
		if file.UpdatePin != nil {
			pin := *file.UpdatePin
			machine.update = &pin
		}
		l.Machines = append(l.Machines, machine)
	}
	// Every token is a principal's own: a collision would let one caller act
	// as another.
	seen := map[[32]byte]string{}
	take := func(who, path string) (string, error) {
		token, err := readToken(path)
		if err != nil {
			return "", fmt.Errorf("%s: %w", who, err)
		}
		key := sha256.Sum256([]byte(token))
		if other, taken := seen[key]; taken {
			return "", fmt.Errorf("%s and %s share one token", who, other)
		}
		seen[key] = who
		return token, nil
	}
	l.Credentials.Tokens = map[string]string{}
	for name, path := range file.Credentials.Principals {
		if name == CachePublisherName || name == ObserverName {
			return l, fmt.Errorf("principal %q has a reserved internal name", name)
		}
		if _, ok := pol.Principal(name); !ok {
			return l, fmt.Errorf("credential for unknown principal %q", name)
		}
		if l.Credentials.Tokens[name], err = take("principal "+name, path); err != nil {
			return l, err
		}
	}
	for name := range pol.Access.Principals {
		if name == CachePublisherName || name == ObserverName {
			return l, fmt.Errorf("principal %q has a reserved internal name", name)
		}
	}
	l.Publisher = Principal{Name: CachePublisherName, CachePublisher: true, Projects: pol.Names()}
	if pol.Access.Observer != nil {
		l.Observer = &Principal{Name: ObserverName, Observer: true, Projects: append([]string{}, pol.Access.Observer.Projects...)}
	}
	if (pol.Access.GitHubLogin != nil && pol.Access.GitHubLogin.Browser != nil) != (file.Credentials.GitHubClientSecret != "") {
		return l, fmt.Errorf("the GitHub client secret goes with the policy's browser login")
	}
	if file.Credentials.GitHubClientSecret != "" {
		secret, err := os.ReadFile(file.Credentials.GitHubClientSecret)
		if err != nil {
			return l, err
		}
		if l.ClientSecret = strings.TrimSpace(string(secret)); l.ClientSecret == "" {
			return l, fmt.Errorf("the GitHub client secret is empty")
		}
	}
	return l, nil
}

// Reload compares the running configuration with the next one. It accepts new
// machines, newer worker topologies, a changed drain mark, and the removal of a
// machine that drains in the running configuration. Every other change needs a
// restart.
func (file File) Reload(next File) (FleetChange, error) {
	before, after := file, next
	before.Machines, after.Machines = nil, nil
	before.Topologies, after.Topologies = nil, nil
	if !reflect.DeepEqual(before, after) {
		return FleetChange{}, fmt.Errorf("reload accepts only machine additions, drain marks and removals of draining machines")
	}
	existing := map[string]MachineFile{}
	for _, m := range file.Machines {
		existing[m.Name] = m
	}
	loaded, err := next.Load()
	if err != nil {
		return FleetChange{}, err
	}
	var change FleetChange
	for i, m := range next.Machines {
		if old, ok := existing[m.Name]; ok {
			old.Drain, m.Drain = false, false
			if old != m {
				return FleetChange{}, fmt.Errorf("reload changes existing machine %q", m.Name)
			}
			if m.Topology != "" {
				prev, desired := file.Topologies[m.Topology], next.Topologies[m.Topology]
				if prev == nil || desired.Revision < prev.Revision || (desired.Revision == prev.Revision && desired.SHA256 != prev.SHA256) {
					return FleetChange{}, fmt.Errorf("reload regresses or conflicts with topology for %q", m.Name)
				}
				if desired.Revision > prev.Revision {
					change.refreshed = append(change.refreshed, loaded.Machines[i])
				}
			}
			delete(existing, m.Name)
		} else {
			change.Added = append(change.Added, loaded.Machines[i])
		}
	}
	for name, old := range existing {
		if !old.Drain {
			return FleetChange{}, fmt.Errorf("reload removes machine %q, which does not drain; drain it first", name)
		}
		change.Removed = append(change.Removed, name)
	}
	sort.Strings(change.Removed)
	change.Draining = next.Drained()
	return change, nil
}
