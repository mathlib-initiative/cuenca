package buildrun

import (
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

func TestOnlyTrustedBuildsWriteMemoryHistory(t *testing.T) {
	published := Config{Output: OutputHead, RecordMemory: true, MemoryProject: "mathlib", CleanProject: true, Spec: workspace.Spec{ToolchainSHA256: "t", CacheKey: "k"}}
	if !trustsMemoryHistory(published, true, false) {
		t.Fatal("a publishing build that ran to its end must write its history")
	}
	session := published
	session.RecordMemory = false
	noProject := published
	noProject.MemoryProject = ""
	patch := published
	patch.Output = OutputNone
	for name, cfg := range map[string]Config{"session": session, "no project": noProject, "patch": patch} {
		if trustsMemoryHistory(cfg, true, false) {
			t.Fatalf("%s build wrote the history", name)
		}
	}
	if trustsMemoryHistory(published, false, false) || trustsMemoryHistory(published, true, true) {
		t.Fatal("an interrupted build or a broken produced log wrote the history")
	}
}

func TestMemoryHistoryLocation(t *testing.T) {
	cfg := Config{MemoryHistoryDir: "/state/memory", MemoryProject: "p", Spec: workspace.Spec{ToolchainSHA256: "t", CacheKey: "k"}}
	if memoryHistoryDir(cfg) != "/state/memory" {
		t.Fatal("explicit directory ignored")
	}
	scope := memoryScope(cfg)
	if scope.Project != "p" || scope.Toolchain != "t" || scope.CacheKey != "k" || scope.Platform == "" {
		t.Fatalf("scope %+v", scope)
	}
	cfg.MemoryHistoryDir = ""
	if memoryHistoryDir(cfg) != "" {
		t.Fatal("a build without manager state has no persistent history")
	}
}
