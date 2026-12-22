package inputcache

const (
	Version         = 1
	MaxLookupInputs = 1024
	MaxLookupBytes  = 1 << 20
	DigestHeader    = "X-Distbuild-Input-Sha256"
	SizeHeader      = "X-Distbuild-Input-Size"
	// ShareHeader: "1" on a PUT asks the worker to share the input with other
	// requests for the same destination and digest, or for the same
	// destination when the PUT carries no digest. The client also sends
	// Expect: 100-continue, so the worker can answer before the body is sent.
	// The digest and size headers remain authoritative.
	ShareHeader = "X-Cuenca-Input-Share"
	// OriginHeader in the reply to a shared PUT names how the worker obtained
	// the content: OriginReceived (this request's body), OriginRestored (the
	// persistent cache) or OriginShared (another request's transfer).
	OriginHeader   = "X-Cuenca-Input-Origin"
	OriginReceived = "received"
	OriginRestored = "restored"
	OriginShared   = "shared"
)

type LookupRequest struct {
	VerifyWorkspace bool         `json:"verify_workspace,omitempty"`
	Inputs          []Descriptor `json:"inputs"`
}
type LookupResponse struct {
	WorkspaceHits  int      `json:"workspace_hits,omitempty"`
	WorkspaceBytes int64    `json:"workspace_bytes,omitempty"`
	Version        int      `json:"version"`
	Hits           []string `json:"hits"`
	Bytes          int64    `json:"bytes"`
}
