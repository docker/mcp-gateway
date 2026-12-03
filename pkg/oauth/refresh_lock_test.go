package oauth

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// useTempRefreshLockDir points the refresh lock files to a temporary directory.
func useTempRefreshLockDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	previous := refreshLockDir
	refreshLockDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { refreshLockDir = previous })
	return dir
}

// memoryTokenStore stands in for the credential store that all gateway processes share.
type memoryTokenStore struct {
	mu    sync.Mutex
	token *oauth2.Token
	saves int
}

func (s *memoryTokenStore) load() (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := *s.token
	return &copied, nil
}

func (s *memoryTokenStore) save(token *oauth2.Token) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := *token
	s.token = &copied
	s.saves++
	return nil
}

// rotatingAuthServer accepts only its newest refresh token and issues a new
// one on every refresh, like authorization servers that rotate refresh tokens.
type rotatingAuthServer struct {
	mu           sync.Mutex
	validRefresh string
	issued       int
	calls        atomic.Int32
}

func (s *rotatingAuthServer) refresh(_ context.Context, token *oauth2.Token) (*oauth2.Token, error) {
	s.calls.Add(1)
	time.Sleep(20 * time.Millisecond) // network round trip

	s.mu.Lock()
	defer s.mu.Unlock()
	if token.RefreshToken != s.validRefresh {
		return nil, errors.New("invalid_grant")
	}
	s.issued++
	s.validRefresh = fmt.Sprintf("refresh-%d", s.issued)
	return &oauth2.Token{
		AccessToken:  fmt.Sprintf("access-%d", s.issued),
		RefreshToken: s.validRefresh,
		Expiry:       time.Now().Add(time.Hour),
	}, nil
}

func expiredToken() *oauth2.Token {
	return &oauth2.Token{AccessToken: "access-0", RefreshToken: "refresh-0", Expiry: time.Now().Add(-time.Minute)}
}

func TestRefreshStoredToken_ConcurrentGatewaysRefreshOnce(t *testing.T) {
	// given
	useTempRefreshLockDir(t)
	store := &memoryTokenStore{token: expiredToken()}
	server := &rotatingAuthServer{validRefresh: "refresh-0"}
	const gateways = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	var refreshedCount atomic.Int32
	errs := make(chan error, gateways)

	// when
	for range gateways {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			refreshed, err := refreshStoredToken(t.Context(), "atlassian-remote", store.load, server.refresh, store.save)
			if refreshed {
				refreshedCount.Add(1)
			}
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	// then
	for err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), server.calls.Load())
	assert.Equal(t, int32(1), refreshedCount.Load())
	assert.Equal(t, 1, store.saves)
	assert.Equal(t, server.validRefresh, store.token.RefreshToken)
}

func TestRefreshStoredToken_ValidTokenIsNotRefreshed(t *testing.T) {
	// given
	useTempRefreshLockDir(t)
	valid := &oauth2.Token{AccessToken: "access-1", RefreshToken: "refresh-1", Expiry: time.Now().Add(time.Hour)}
	store := &memoryTokenStore{token: valid}
	server := &rotatingAuthServer{validRefresh: "refresh-1"}

	// when
	refreshed, err := refreshStoredToken(t.Context(), "atlassian-remote", store.load, server.refresh, store.save)

	// then
	require.NoError(t, err)
	assert.False(t, refreshed)
	assert.Equal(t, int32(0), server.calls.Load())
	assert.Equal(t, 0, store.saves)
}

func TestRefreshStoredToken_TokenRequestHasDeadline(t *testing.T) {
	// given
	useTempRefreshLockDir(t)
	store := &memoryTokenStore{token: expiredToken()}
	var deadline time.Time
	var hasDeadline bool
	refresh := func(ctx context.Context, _ *oauth2.Token) (*oauth2.Token, error) {
		deadline, hasDeadline = ctx.Deadline()
		return &oauth2.Token{AccessToken: "access-1", RefreshToken: "refresh-1", Expiry: time.Now().Add(time.Hour)}, nil
	}

	// when
	_, err := refreshStoredToken(t.Context(), "atlassian-remote", store.load, refresh, store.save)

	// then
	require.NoError(t, err)
	require.True(t, hasDeadline)
	assert.WithinDuration(t, time.Now().Add(refreshRequestTimeout), deadline, 5*time.Second)
}

func TestRefreshStoredToken_ReleasesLockAfterFailedRefresh(t *testing.T) {
	// given
	useTempRefreshLockDir(t)
	store := &memoryTokenStore{token: expiredToken()}
	server := &rotatingAuthServer{validRefresh: "refresh-0"}
	failOnce := true
	refresh := func(ctx context.Context, token *oauth2.Token) (*oauth2.Token, error) {
		if failOnce {
			failOnce = false
			return nil, errors.New("temporarily unavailable")
		}
		return server.refresh(ctx, token)
	}

	// when
	_, firstErr := refreshStoredToken(t.Context(), "atlassian-remote", store.load, refresh, store.save)
	refreshed, secondErr := refreshStoredToken(t.Context(), "atlassian-remote", store.load, refresh, store.save)

	// then
	require.ErrorContains(t, firstErr, "token refresh failed")
	require.NoError(t, secondErr)
	assert.True(t, refreshed)
	assert.Equal(t, "refresh-1", store.token.RefreshToken)
}

func TestRefreshStoredToken_GivesUpWhenLockIsHeldTooLong(t *testing.T) {
	// given
	dir := useTempRefreshLockDir(t)
	other := flock.New(filepath.Join(dir, "atlassian-remote.lock"))
	locked, err := other.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	t.Cleanup(func() { _ = other.Unlock() })
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	store := &memoryTokenStore{token: expiredToken()}
	server := &rotatingAuthServer{validRefresh: "refresh-0"}

	// when
	_, err = refreshStoredToken(ctx, "atlassian-remote", store.load, server.refresh, store.save)

	// then
	require.ErrorContains(t, err, "waiting for OAuth refresh lock for atlassian-remote")
	assert.Equal(t, int32(0), server.calls.Load())
	assert.Equal(t, 0, store.saves)
}

func TestRefreshStoredToken_RefreshesWithoutLockWhenLockDirIsUnavailable(t *testing.T) {
	// given
	previous := refreshLockDir
	refreshLockDir = func() (string, error) { return "", errors.New("no home directory") }
	t.Cleanup(func() { refreshLockDir = previous })
	store := &memoryTokenStore{token: expiredToken()}
	server := &rotatingAuthServer{validRefresh: "refresh-0"}

	// when
	refreshed, err := refreshStoredToken(t.Context(), "atlassian-remote", store.load, server.refresh, store.save)

	// then
	require.NoError(t, err)
	assert.True(t, refreshed)
	assert.Equal(t, "refresh-1", store.token.RefreshToken)
}
