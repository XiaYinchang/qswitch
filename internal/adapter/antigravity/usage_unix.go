//go:build !windows

package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"qswitch/internal/adapter"
	"qswitch/internal/paths"
)

// IsolatedUsage asks the installed CLI for one enrolled account's windows.
// Never run a PATH lookup with a credential, switch the live login, or give
// the child renewal rights. The CLI response itself contains no account ID.
func (c CredentialsClient) IsolatedUsage(ctx context.Context, home, endpoint string, want adapter.Identity, raw []byte) []byte {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return nil // requires Unix inherited descriptors and /dev/fd
	}
	endpoint, err := allowedCloudEndpoint(endpoint)
	if err != nil || !filepath.IsAbs(home) || want.StableID == "" || want.Email == "" {
		return nil
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return nil
	}
	bin := filepath.Join(paths.DefaultBinDir(home), "agy")
	for _, path := range []string{home, filepath.Join(home, ".local"), filepath.Dir(bin), bin} {
		info, err := os.Lstat(path)
		if err != nil || !ownedByCurrentUser(info) || info.Mode().Perm()&0022 != 0 || (path != bin && !info.IsDir()) ||
			(path == bin && (!info.Mode().IsRegular() || info.Mode().Perm()&0100 == 0)) {
			return nil
		}
	}
	cred, err := parseConsumerCredential(raw)
	if err != nil || cred.Token.AccessToken == "" || time.Until(cred.Token.Expiry) < time.Minute {
		return nil
	}
	// Construct a new payload rather than copying any stored metadata.
	payload, err := json.Marshal(Credential{AuthMethod: cred.AuthMethod, Unified: cred.Unified, Token: &OAuthToken{
		AccessToken: cred.Token.AccessToken, TokenType: cred.Token.TokenType, Expiry: cred.Token.Expiry,
	}})
	if err != nil || len(payload) > 4096 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	matches := func() bool {
		id, err := c.Verify(ctx, payload)
		return err == nil && id.StableID == want.StableID && strings.EqualFold(id.Email, want.Email)
	}
	if !matches() {
		return nil
	}
	dir, err := os.MkdirTemp("", "qswitch-usage-")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(dir)
	gemini := filepath.Join(dir, ".gemini")
	data := filepath.Join(gemini, "antigravity-cli")
	if os.MkdirAll(data, 0700) != nil {
		return nil
	}
	file := filepath.Join(data, cliLoginFile)
	if cred.Unified {
		file = filepath.Join(data, unifiedCLIFile)
		if os.WriteFile(filepath.Join(gemini, unifiedMarker), nil, 0600) != nil || os.WriteFile(file+"-session", nil, 0600) != nil {
			return nil
		}
	}
	// Keep the default profile, platform keychain scope, workspace, plugins
	// and environment overrides out of this one-shot observation.
	env := []string{"HOME=" + dir, "TMPDIR=" + dir, "PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"ANTIGRAVITY_CREDENTIAL_SCOPE=" + filepath.Base(dir), "ANTIGRAVITY_GEMINI_DIR=" + gemini,
		"ANTIGRAVITY_APP_DATA_DIR=" + data, "CLOUD_CODE_URL=" + endpoint, "AGY_CLI_DISABLE_AUTO_UPDATE=true"}
	empty := exec.CommandContext(ctx, bin, "login", "--status")
	empty.Dir, empty.Env, empty.WaitDelay = dir, env, time.Second
	output, err := empty.CombinedOutput()
	if err == nil || empty.ProcessState == nil || empty.ProcessState.ExitCode() != 1 ||
		!bytes.Contains(output, []byte("Error: not signed in;")) {
		return nil
	}
	// The login file is only a link to the child's read end of a pipe.
	// A different login backend cannot pass the consumption check below.
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil
	}
	defer reader.Close()
	_, err = writer.Write(payload)
	if writer.Close() != nil || err != nil || os.Symlink("/dev/fd/3", file) != nil {
		return nil
	}
	cmd := exec.CommandContext(ctx, bin, "usage", "--json")
	cmd.Dir, cmd.Env, cmd.WaitDelay = dir, env, time.Second
	cmd.ExtraFiles = []*os.File{reader}
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return nil
	}
	stop := context.AfterFunc(ctx, func() { _ = out.Close() })
	defer stop()
	const limit = 1 << 20
	output, err = io.ReadAll(io.LimitReader(out, limit+1))
	if err != nil || len(output) > limit {
		cancel()
	}
	if cmd.Wait() != nil || ctx.Err() != nil {
		return nil
	}
	if _, err := reader.Read(make([]byte, 1)); err != io.EOF || !matches() {
		return nil
	}
	return output
}
