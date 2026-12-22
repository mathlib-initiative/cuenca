// Package attemptid defines the routing boundary for one prepared build snapshot.
package attemptid

import "fmt"

const Header = "X-Lake-Dist-Attempt"

// Validate permits an empty ID: a pool that no build scopes, which only
// tests and roots given without a workspace description use. IDs identify
// builds; they do not need to contain a Git commit.
func Validate(id string) error {
	if len(id) > 128 {
		return fmt.Errorf("attempt ID exceeds 128 characters")
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == ':') {
			return fmt.Errorf("attempt ID must contain only letters, digits, '.', ':', '-' or '_'")
		}
	}
	return nil
}
