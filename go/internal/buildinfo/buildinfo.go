// Package buildinfo names the build of the cuenca programs.
package buildinfo

// revision is set at link time:
//
//	go build -ldflags "-X github.com/mathlib-initiative/cuenca/go/internal/buildinfo.revision=<commit>"
var revision = ""

// Revision identifies this build of the cuenca programs: the stub,
// coordinator, worker, host and controller programs. The participants of one
// build must run the same revision, because they share wire formats and
// on-disk records that no version number covers. It is not part of the
// build cache identity: a new cuenca revision compiles the same
// outputs, so cached artifacts stay valid across it.
//
// A build without the link-time value is "development", and two different
// development builds compare equal. A deployment delivers one image with
// every program in it, built with the value, to all machines of a fleet.
func Revision() string {
	if revision == "" {
		return "development"
	}
	return revision
}
