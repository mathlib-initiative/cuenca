package cacheservice

import (
	"fmt"
	"slices"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/controller"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// onHead moves the fixture's last finalization to another machine.
func (f *fixture) onHead(machine string) controller.CacheFinalization {
	f.controller.mu.Lock()
	defer f.controller.mu.Unlock()
	last := &f.controller.jobs[len(f.controller.jobs)-1]
	last.Machine = machine
	return *last
}

func TestASecondHeadPublishesFromItsOwnStore(t *testing.T) {
	f, _ := published(t)
	f.service.config.Heads = []string{"head", "w2"}
	job := f.onHead("w2")
	f.once()
	if acks := f.acks("published"); len(acks) != 1 || acks[0].Attempt != job.Attempt {
		t.Fatalf("acks %+v", f.controller.acks)
	}
	if len(f.hosts.headHosts) == 0 || slices.ContainsFunc(f.hosts.headHosts, func(h string) bool { return h != "w2" }) {
		t.Fatalf("head-only calls went to %v, want only w2", f.hosts.headHosts)
	}
}

func TestAFinalizationOfAMachineThatIsNoHeadIsRefused(t *testing.T) {
	f, _ := published(t)
	f.onHead("w1")
	f.once()
	// A finalization that does not match the configuration gets no ack: the
	// controller keeps it pending until the configuration names its head.
	if len(f.controller.acks) != 0 {
		t.Fatalf("acks %+v", f.controller.acks)
	}
	if len(f.hosts.headHosts) != 0 {
		t.Fatalf("a refused finalization called %v", f.hosts.headHosts)
	}
}

func TestEnrolledFleetCanExceedOneBuild(t *testing.T) {
	f, job := published(t)
	config := &f.service.config
	job.Workers = nil
	for i := 1; i <= 150; i++ {
		name := fmt.Sprintf("worker-%d", i)
		host := config.Hosts["w1"]
		host.InstanceID = fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		host.URL = fmt.Sprintf("https://10.79.1.%d:8090", i)
		config.Hosts[name] = host
		job.Workers = append(job.Workers, name)
	}
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}
	job.Workers = job.Workers[:workspace.MaxWorkers+1]
	if err := f.service.checkJob(job); err == nil {
		t.Fatal("accepted more workers than a single build can use")
	}
	job.Workers = job.Workers[:workspace.MaxWorkers]
	if err := f.service.checkJob(job); err != nil {
		t.Fatal(err)
	}
}

func TestConfigHeadsAndVersion(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	v2 := f.config
	if err := v2.Validate(); err != nil {
		t.Fatal(err)
	}
	// No heads is valid: the cache service then refuses every finalization.
	empty := v2
	empty.Heads = []string{}
	if err := empty.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]func(Config) Config{
		"heads missing":   func(c Config) Config { c.Heads = nil; return c },
		"no hosts":        func(c Config) Config { c.Heads = []string{}; c.Hosts = nil; return c },
		"unknown head":    func(c Config) Config { c.Heads = []string{"elsewhere"}; return c },
		"repeated head":   func(c Config) Config { c.Heads = []string{"head", "head"}; return c },
		"bad environment": func(c Config) Config { c.Toolchains = nil; return c },
		"version 1":       func(c Config) Config { c.Version = 1; return c },
		"version 3":       func(c Config) Config { c.Version = 3; return c },
	} {
		if err := c(v2).Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
