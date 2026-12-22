// Package hoststate names the directories of one machine's state. The host
// service and the build of an attempt run in separate processes on the
// same machine and use the same workspace manager, source objects and attempt
// records; both take the paths from here.
package hoststate

import "path/filepath"

// Layout is the state directory of one machine.
type Layout string

// Workspaces is the state of the workspace manager. Its files are guarded
// by file locks, so several processes can open it.
func (l Layout) Workspaces() string { return filepath.Join(string(l), "workspaces") }

// HostSlots holds the slot locks that bound the compilers of this machine.
// A build with a head worker derives the same path from its workspace manager.
func (l Layout) HostSlots() string { return filepath.Join(l.Workspaces(), "host-slots") }

// Mirrors holds the Git mirrors of the recipe source format.
func (l Layout) Mirrors() string { return filepath.Join(string(l), "git-mirrors") }

// Execution is the state of the worker supervisor.
func (l Layout) Execution() string { return filepath.Join(string(l), "execution") }

// Sources holds the source objects, each named by its SHA-256.
func (l Layout) Sources() string { return filepath.Join(string(l), "sources") }

// Source is the path of one source object.
func (l Layout) Source(digest string) string { return filepath.Join(l.Sources(), digest) }

// Attempts is the state of the attempt store.
func (l Layout) Attempts() string { return filepath.Join(string(l), "attempts") }

// Preparations is the state of the pinned source preparation store.
func (l Layout) Preparations() string { return filepath.Join(string(l), "preparations") }

// CaptureMirrors holds the Git mirrors that the preparation sandbox writes.
// They stay separate from Mirrors: nothing trusts their content, and the
// preparation store applies their byte budget while no capture runs.
func (l Layout) CaptureMirrors() string { return filepath.Join(string(l), "capture-mirrors") }
