package buildrun

import (
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

func TestParticipantPackageLayout(t *testing.T) {
	spec := workspace.Spec{ParticipantID: "worker"}
	description := func(base string) buildcontext.Description {
		lake := base + "/lean/.lake"
		return buildcontext.Description{Version: buildcontext.FlexibleVersion, ParticipantID: spec.ParticipantID,
			Workspace: base, LakeDir: lake,
			BuildDirectories: []string{lake + "/build", lake + "/packages/pkg/lean/.lake/build"}}
	}
	head, worker := description("/a/repo"), description("/worker/b/repo")
	if err := compatibleParticipant(spec, worker, head); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*buildcontext.Description){
		func(w *buildcontext.Description) { w.LakeDir = w.Workspace + "/src/.lake" },
		func(w *buildcontext.Description) { w.PackagesFile = w.Workspace + "/packages.json" },
		func(w *buildcontext.Description) { w.BuildDirectories = w.BuildDirectories[:1] },
		func(w *buildcontext.Description) { w.BuildDirectories[1] = w.LakeDir + "/packages/pkg/.lake/build" },
	} {
		worker := description("/worker/b/repo")
		change(&worker)
		if err := compatibleParticipant(spec, worker, head); err == nil {
			t.Fatalf("accepted incompatible worker %+v", worker)
		}
	}
}
