package identity

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/mathlib-initiative/cuenca/go/internal/policy"
)

// GitHub Actions OIDC trust policy. The JWT library verifies the RS256
// signature and the registered time claims; this file fixes the issuer, the
// key source and the claim policy, and names request owners.
const (
	Issuer          = "https://token.actions.githubusercontent.com"
	jwksPath        = "/.well-known/jwks"
	maxToken        = 16384
	maxJWKS         = 256 << 10
	keyTTL          = 300 * time.Second
	refreshInterval = 30 * time.Second
	maxLifetime     = 600
	leeway          = 30 * time.Second
	maxKeys         = 32
)

var (
	numberClaim = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	shaClaim    = regexp.MustCompile(`^[a-f0-9]{40}$`)
	// events per revision mode: a caller_sha build follows a push only.
	modeEvents = map[string][]string{policy.CallerSHA: {"push"}, policy.RequestedCommit: {"push", "workflow_dispatch"}}
	// evidence is the claim set stored with a request.
	evidenceClaims = []string{"repository", "repository_id", "repository_owner_id", "run_id", "run_attempt", "actor_id",
		"event_name", "ref", "sha", "workflow_ref", "workflow_sha", "job_workflow_ref", "job_workflow_sha"}
)

// GitHubOIDC verifies GitHub Actions OIDC tokens against the policy.
type GitHubOIDC struct {
	config policy.GitHubOIDC
	keys   *signingKeys
	now    func() time.Time
}

// NewGitHubOIDC returns the verifier of a validated policy's github_oidc.
func NewGitHubOIDC(p policy.Policy) *GitHubOIDC {
	u := newUpstream(5*time.Second, maxJWKS)
	return newGitHubOIDC(*p.Access.GitHubOIDC, u, time.Now)
}

func newGitHubOIDC(c policy.GitHubOIDC, u *upstream, now func() time.Time) *GitHubOIDC {
	fetch := func(ctx context.Context) ([]byte, error) {
		status, data, err := u.call(ctx, actionsHost, "GET", jwksPath, nil, nil)
		if err != nil || status != 200 {
			return nil, ErrUnavailable
		}
		return data, nil
	}
	return &GitHubOIDC{config: c, keys: &signingKeys{fetch: fetch, now: now}, now: now}
}

// signingKeys caches GitHub's RSA signing keys for keyTTL and fetches at
// most once per refreshInterval, so unknown key IDs cannot drive fetches.
type signingKeys struct {
	mu        sync.Mutex
	fetch     func(context.Context) ([]byte, error)
	now       func() time.Time
	keys      map[string]*rsa.PublicKey
	expires   time.Time
	nextFetch time.Time
}

func (s *signingKeys) get(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if key, ok := s.keys[kid]; ok && now.Before(s.expires) {
		return key, nil
	}
	if now.Before(s.nextFetch) {
		return nil, ErrUnavailable
	}
	s.nextFetch = now.Add(refreshInterval)
	// All callers share the fetch, so it does not end with the caller that
	// starts it. fetch has its own time limit.
	data, err := s.fetch(context.WithoutCancel(ctx))
	if err != nil {
		return nil, ErrUnavailable
	}
	keys, err := parseJWKS(data)
	if err != nil {
		return nil, ErrUnavailable
	}
	s.keys, s.expires = keys, s.now().Add(keyTTL)
	if key, ok := keys[kid]; ok {
		return key, nil
	}
	return nil, ErrUnauthorized
}

// parseJWKS reads the RS256 signature keys of a key set; other keys are
// skipped. Every key has at least 2048 bits.
func parseJWKS(data []byte) (map[string]*rsa.PublicKey, error) {
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Alg string `json:"alg"`
			Use string `json:"use"`
			Kid any    `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(data, &set); err != nil || len(set.Keys) < 1 || len(set.Keys) > maxKeys {
		return nil, errors.New("invalid signing key set")
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" || (k.Alg != "" && k.Alg != "RS256") || (k.Use != "" && k.Use != "sig") {
			continue
		}
		kid, ok := k.Kid.(string)
		if !ok || len(kid) < 1 || len(kid) > 128 || keys[kid] != nil {
			return nil, errors.New("invalid signing key identifier")
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(e) == 0 || len(e) > 4 {
			return nil, errors.New("invalid signing key")
		}
		key := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		if key.N.BitLen() < 2048 || key.E < 3 || key.E%2 == 0 {
			return nil, errors.New("invalid signing key size")
		}
		keys[kid] = key
	}
	if len(keys) == 0 {
		return nil, errors.New("no signing keys")
	}
	return keys, nil
}

// Verify authenticates one OIDC token. A token from no configured workflow
// is ErrUnauthorized; an unreachable key set is ErrUnavailable.
func (o *GitHubOIDC) Verify(ctx context.Context, token string) (Caller, error) {
	if len(token) < 1 || len(token) > maxToken {
		return Caller{}, ErrUnauthorized
	}
	var keyErr error
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithIssuer(Issuer),
		jwt.WithLeeway(leeway),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithJSONNumber(),
		jwt.WithTimeFunc(o.now),
	)
	claims := jwt.MapClaims{}
	_, err := parser.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		kid, ok := t.Header["kid"].(string)
		if t.Header["alg"] != "RS256" || t.Header["typ"] != "JWT" || !ok || len(kid) < 1 || len(kid) > 128 {
			keyErr = ErrUnauthorized
			return nil, keyErr
		}
		for _, name := range []string{"jku", "x5u", "crit", "jwk", "x5c"} {
			if _, present := t.Header[name]; present {
				keyErr = ErrUnauthorized
				return nil, keyErr
			}
		}
		key, err := o.keys.get(ctx, kid)
		keyErr = err
		return key, err
	})
	if errors.Is(keyErr, ErrUnavailable) {
		return Caller{}, ErrUnavailable
	}
	if err != nil {
		return Caller{}, ErrUnauthorized
	}
	return o.match(claims)
}

func (o *GitHubOIDC) match(claims jwt.MapClaims) (Caller, error) {
	str := func(name string) string { s, _ := claims[name].(string); return s }
	if aud, ok := claims["aud"].(string); !ok || aud != o.config.Audience {
		return Caller{}, ErrUnauthorized // one string audience, exactly
	}
	exp, ok1 := integer(claims["exp"])
	iat, ok2 := integer(claims["iat"])
	nbf, ok3 := integer(claims["nbf"])
	if !ok1 || !ok2 || !ok3 || exp-iat <= 0 || exp-iat > maxLifetime || nbf > exp {
		return Caller{}, ErrUnauthorized
	}
	for _, name := range []string{"sub", "jti"} {
		if len(str(name)) > 512 || !printableClaim(str(name)) {
			return Caller{}, ErrUnauthorized
		}
	}
	if str("ref_type") != "branch" {
		return Caller{}, ErrUnauthorized
	}
	for _, name := range []string{"repository_id", "repository_owner_id", "run_id", "run_attempt", "actor_id"} {
		if !numberClaim.MatchString(str(name)) {
			return Caller{}, ErrUnauthorized
		}
	}
	for _, name := range []string{"sha", "workflow_sha", "job_workflow_sha"} {
		if !shaClaim.MatchString(str(name)) {
			return Caller{}, ErrUnauthorized
		}
	}
	for project, w := range o.config.Projects {
		if str("repository") != w.Repository || str("repository_id") != w.RepositoryID || str("repository_owner_id") != w.RepositoryOwnerID ||
			str("ref") != w.Ref || str("workflow_ref") != w.WorkflowRef || str("job_workflow_ref") != w.JobWorkflowRef ||
			str("job_workflow_sha") != w.JobWorkflowSHA() || !contains(modeEvents[w.Mode()], str("event_name")) {
			continue
		}
		evidence := map[string]string{}
		for _, name := range evidenceClaims {
			evidence[name] = str(name)
		}
		c := Caller{Kind: KindGitHubOIDC, Principal: w.Principal, Owner: workflowOwner(project, evidence), Projects: []string{project},
			RevisionMode: w.Mode(), Actions: evidence}
		if w.Mode() == policy.CallerSHA {
			c.Commit = evidence["sha"]
		}
		return c, nil
	}
	return Caller{}, ErrUnauthorized
}

// workflowOwner names the requests of one workflow run attempt.
func workflowOwner(project string, e map[string]string) string {
	data, _ := json.Marshal([]string{Issuer, project, e["repository_owner_id"], e["repository_id"], e["run_id"], e["run_attempt"]})
	sum := sha256.Sum256(data)
	return "gh-" + hex.EncodeToString(sum[:])[:50]
}

// printableClaim checks a non-empty value of visible ASCII; callers bound its length.
func printableClaim(s string) bool {
	if len(s) < 1 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 33 || s[i] > 126 {
			return false
		}
	}
	return true
}

func contains(list []string, s string) bool {
	return slices.Contains(list, s)
}
