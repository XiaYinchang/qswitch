package antigravity

import (
	"context"

	"qswitch/internal/adapter"
)

// Windows has no /dev/fd. Keep the verified live-client fallback only.
func (CredentialsClient) IsolatedUsage(context.Context, string, string, adapter.Identity, []byte) []byte {
	return nil
}
