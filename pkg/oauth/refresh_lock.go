package oauth

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
	"golang.org/x/oauth2"

	"github.com/docker/mcp-gateway/pkg/log"
	"github.com/docker/mcp-gateway/pkg/user"
)

const (
	// refreshLockRetryDelay is the polling interval while waiting for the lock.
	refreshLockRetryDelay = 50 * time.Millisecond
	// refreshRequestTimeout bounds the token request made while holding the
	// lock, so that a hanging authorization server cannot block the other
	// processes. It is shorter than refreshLockTimeout.
	refreshRequestTimeout = 20 * time.Second
)

// refreshLockTimeout bounds how long a refresh waits for another process
// that is refreshing the same server's token.
//
// The time of one token request is enough in the usual case. A process that
// gets the lock after a successful refresh finds a valid stored token and
// releases the lock without a request, so the waiting times of several
// processes do not add up. The wait runs out only when lock holders take
// longer, for example when token requests hang or the credential store is
// slow. Then refreshStoredToken reads the stored token once more without the
// lock; if it is still not valid, Provider.Run tries again later.
//
// It is a variable so tests can shorten it.
var refreshLockTimeout = 30 * time.Second

// refreshLockDir returns the directory that holds the per-server refresh lock
// files. It is a variable so tests can point it to a temporary directory.
var refreshLockDir = func() (string, error) {
	homeDir, err := user.HomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(homeDir, ".docker", "mcp", "oauth-refresh-locks"), nil
}

// refreshStoredToken refreshes the stored OAuth token of one server while
// holding a lock that is shared by all gateway processes on this machine.
//
// Every gateway process runs its own provider loop, and all loops wake up at
// the same moment (token expiry minus 10 seconds). Without the lock they all
// send the same refresh token to the authorization server. Servers that rotate
// refresh tokens issue a different new refresh token for each request and keep
// only the newest one valid, while each process stores its own result. When the
// last stored token is not the newest one issued, the next refresh fails with
// invalid_grant and the user has to authorize again.
//
// With the lock, the first process refreshes and stores the new token. The
// others then load the stored token, see that it is still valid, and use it
// without calling the authorization server. refreshed reports whether this call
// stored a new token. Errors from load and save are returned as they are.
//
// If the wait for the lock runs out, the lock holder may already have stored a
// new token and still be busy, for example while the credential helper removes
// a legacy entry. A valid stored token is then handled as if this process had
// got the lock and found that token, so that the caller still reloads its
// connection. If ctx has ended, the stored token is not read.
func refreshStoredToken(
	ctx context.Context,
	serverName string,
	load func() (*oauth2.Token, error),
	refresh func(context.Context, *oauth2.Token) (*oauth2.Token, error),
	save func(*oauth2.Token) error,
) (refreshed bool, err error) {
	unlock, err := lockRefresh(ctx, serverName)
	if err != nil {
		if ctx.Err() == nil {
			if token, loadErr := load(); loadErr == nil && token.Valid() {
				log.Logf("- Stored token for %s was refreshed by another process that still holds the lock, skipping refresh", serverName)
				return false, nil
			}
		}
		return false, err
	}
	defer unlock()

	token, err := load()
	if err != nil {
		return false, err
	}
	if token.Valid() {
		log.Logf("- Stored token for %s is still valid (refreshed by another process), skipping refresh", serverName)
		return false, nil
	}

	refreshCtx, cancel := context.WithTimeout(ctx, refreshRequestTimeout)
	defer cancel()
	refreshedToken, err := refresh(refreshCtx, token)
	if err != nil {
		return false, fmt.Errorf("token refresh failed: %w", err)
	}
	if err := save(refreshedToken); err != nil {
		return false, err
	}
	return true, nil
}

// lockRefresh takes the cross-process refresh lock for serverName and returns
// the function that releases it. If the lock file cannot be created, the
// refresh goes ahead without the lock, as before this lock existed.
func lockRefresh(ctx context.Context, serverName string) (func(), error) {
	dir, err := refreshLockDir()
	if err == nil {
		err = os.MkdirAll(dir, 0o700)
	}
	if err != nil {
		log.Logf("! Cannot create OAuth refresh lock for %s, refreshing without it: %v", serverName, err)
		return func() {}, nil
	}

	fileLock := flock.New(filepath.Join(dir, url.PathEscape(serverName)+".lock"))
	lockCtx, cancel := context.WithTimeout(ctx, refreshLockTimeout)
	defer cancel()

	locked, err := fileLock.TryLockContext(lockCtx, refreshLockRetryDelay)
	switch {
	case err != nil && lockCtx.Err() == nil:
		// The lock file itself is unusable (for example, a read-only file system).
		log.Logf("! Cannot use OAuth refresh lock for %s, refreshing without it: %v", serverName, err)
		return func() {}, nil
	case err != nil:
		return nil, fmt.Errorf("another process still holds the OAuth refresh lock for %s, no token request was sent: %w", serverName, err)
	case !locked:
		return nil, fmt.Errorf("could not take OAuth refresh lock for %s", serverName)
	}
	return func() {
		if err := fileLock.Unlock(); err != nil {
			log.Logf("! Failed to release OAuth refresh lock for %s: %v", serverName, err)
		}
	}, nil
}
