package buildrun

import (
	"fmt"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// headReusable reports whether a later reader may trust the outputs in the
// head workspace by Lake's traces at the end of a build. Only this
// function holds the rule. retainsHead uses it to keep a head for native
// cache publication or for the next build of a session.
//
// The rule: Lake ran to its end (with any exit status), and the produced
// log is whole. A Lake that was killed or cancelled gives no reusable head.
// The reason is the order of Lake's writes (Lean,
// src/lake/Lake/Build):
//
//   - A compile job is safe at any stop. buildAction (Common.lean) deletes
//     the trace before the build and writes it after the outputs, and
//     Module.buildLean removes the old outputs first. A stopped job leaves
//     outputs without a trace, and Lake builds the module again. A failed
//     job leaves no output, because the stub and the head worker publish the
//     outputs of a job only when it succeeded.
//   - A cache restore is not safe. Module.recBuildElabArts.fetchFromCache?
//     (Module.lean) and buildArtifactUnlessUpToDate (Common.lean) write the
//     trace with writeFetchTrace first and restore the outputs after it.
//     restoreArtifact keeps a file that exists, and Module.checkExists tests
//     existence only. Its copy fallback (copyFile) is not atomic, and leantar
//     writes the outputs and the trace of an unpacked archive itself. A Lake
//     that stopped inside a restore can therefore leave a missing or truncated
//     output under a trace that says "up to date". A later Lake restores a
//     missing file again, but it accepts a truncated one.
//
// A broken produced log prevents the head from auditing the declared
// outputs. Keep unaudited workspaces out of templates and publication.
func headReusable(head buildcontext.Description, lakeRanToEnd, producedLogBroken bool) bool {
	return head.LakeDir != "" && lakeRanToEnd && !producedLogBroken
}

// retainsHead reports whether the build keeps its head workspace, for native
// cache publication or for a build session: the caller asked for it
// (OutputHead), the head is reusable, and the build succeeded with its steps
// after Lake, or failed in Lake and the caller keeps such heads
// (KeepFailedHead).
func retainsHead(cfg Config, head buildcontext.Description, lakeRanToEnd, succeeded, producedLogBroken bool) bool {
	return cfg.Output == OutputHead && headReusable(head, lakeRanToEnd, producedLogBroken) && (succeeded || cfg.KeepFailedHead)
}

// endFacts are what decide reads: what Lake did, what the build did above
// it, and how the build's context ended. They are read before the cleanup.
type endFacts struct {
	// lakeState is "succeeded" or "failed" when Lake ran to its end and
	// lakeEnded is set; otherwise it is the state before the end.
	lakeState string
	lakeEnded bool
	// producedLogBroken means that the head output audit failed.
	// executorFault: a job ended with an executor error.
	producedLogBroken, executorFault bool
	// outputs is the failure of an output that the request asked for, or of
	// a step after Lake.
	outputs error
	// deadline: the build's deadline ended its context. signalled: the
	// caller's context ended. cancelRequested: such a signal is a
	// cancellation (Config.CancelFile).
	deadline, signalled, cancelRequested bool
	// reason is the kind of an infrastructure failure where the build knew
	// it.
	reason string
	// lost: a watcher ended the build's context, a worker host was not
	// reached or did not do what it was asked, or the workers did not
	// register in time.
	lost bool
}

// outcome is the end state of a build. cause is the failure that the
// decision itself adds before the build's own error.
type outcome struct {
	state, failure, reason string
	cause                  error
}

// decide gives the state of a build from what the build did, not from its
// cleanup. A build that Lake finished keeps Lake's outcome when nothing
// above Lake failed. Every other end is a failure of the build, or a
// cancellation.
func decide(f endFacts) outcome {
	lakeOutcome := f.lakeEnded && !f.producedLogBroken && !f.executorFault && (f.lakeState == "succeeded" || f.lakeState == "failed")
	switch {
	case lakeOutcome && f.lakeState == "failed":
		return outcome{state: "failed", failure: FailureBuild}
	case lakeOutcome && f.outputs != nil:
		return outcome{state: "failed", failure: FailureOutputs}
	case lakeOutcome:
		return outcome{state: f.lakeState}
	case f.deadline:
		return outcome{state: "failed", failure: FailureInfrastructure, reason: ReasonDeadline, cause: errDeadline}
	case f.signalled && f.cancelRequested:
		return outcome{state: "cancelled"}
	case f.signalled:
		return outcome{state: "failed", failure: FailureInfrastructure, reason: ReasonInterrupted,
			cause: fmt.Errorf("a signal stopped the build and no cancellation was asked for")}
	}
	o := outcome{state: "failed", failure: FailureInfrastructure, reason: ReasonSetup}
	switch {
	case f.reason != "":
		o.reason = f.reason
	case f.lost:
		// Another set of hosts can succeed.
		o.reason = ReasonLost
	}
	return o
}
