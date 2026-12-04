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

// responseGap is the time between two responses of previousTokenAuthServer.
const responseGap = 2 * time.Millisecond

// previousTokenAuthServer rotates refresh tokens like Cloudflare's
// workers-oauth-provider: it accepts the newest refresh token and the one that
// was used for the last refresh. Several refreshes with the same refresh token
// therefore all succeed, and each one returns a different new refresh token.
//
// It answers in the reverse order of processing, responseGap apart: the
// request it processes first gets its response last. When several processes
// refresh at the same time, the token stored last is then the oldest one
// issued, which the server no longer accepts.
type previousTokenAuthServer struct {
	mu       sync.Mutex
	current  string
	previous string
	issued   int
	calls    atomic.Int32
	// firstResponseDelay is the response delay of the first processed request.
	firstResponseDelay time.Duration
}

func (s *previousTokenAuthServer) refresh(_ context.Context, token *oauth2.Token) (*oauth2.Token, error) {
	s.calls.Add(1)

	s.mu.Lock()
	if token.RefreshToken != s.current && token.RefreshToken != s.previous {
		s.mu.Unlock()
		return nil, errors.New("invalid_grant")
	}
	s.issued++
	issued := s.issued
	s.previous = token.RefreshToken
	s.current = fmt.Sprintf("refresh-%d", issued)
	s.mu.Unlock()

	time.Sleep(max(0, s.firstResponseDelay-time.Duration(issued-1)*responseGap))
	return &oauth2.Token{
		AccessToken:  fmt.Sprintf("access-%d", issued),
		RefreshToken: fmt.Sprintf("refresh-%d", issued),
		Expiry:       time.Now().Add(time.Hour),
	}, nil
}

func (s *previousTokenAuthServer) accepts(refreshToken string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return refreshToken == s.current || refreshToken == s.previous
}

func expiredToken() *oauth2.Token {
	return &oauth2.Token{AccessToken: "access-0", RefreshToken: "refresh-0", Expiry: time.Now().Add(-time.Minute)}
}

// refreshFromGateways calls refreshStoredToken from several goroutines at the
// same moment, each with its own lock handle, like gateway processes that wake
// up at the same token expiry. It fails the test if any call returns an error
// and returns how many calls stored a new token.
func refreshFromGateways(
	t *testing.T,
	gateways int,
	store *memoryTokenStore,
	refresh func(context.Context, *oauth2.Token) (*oauth2.Token, error),
) int32 {
	t.Helper()
	start := make(chan struct{})
	var wg sync.WaitGroup
	var refreshedCount atomic.Int32
	errs := make(chan error, gateways)
	for range gateways {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			refreshed, err := refreshStoredToken(t.Context(), "atlassian-remote", store.load, refresh, store.save)
			if refreshed {
				refreshedCount.Add(1)
			}
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	return refreshedCount.Load()
}

func TestRefreshStoredToken_ConcurrentGatewaysRefreshOnce(t *testing.T) {
	// given
	useTempRefreshLockDir(t)
	store := &memoryTokenStore{token: expiredToken()}
	server := &rotatingAuthServer{validRefresh: "refresh-0"}

	// when
	refreshedCount := refreshFromGateways(t, 8, store, server.refresh)

	// then
	assert.Equal(t, int32(1), server.calls.Load())
	assert.Equal(t, int32(1), refreshedCount)
	assert.Equal(t, 1, store.saves)
	assert.Equal(t, server.validRefresh, store.token.RefreshToken)
}

func TestRefreshStoredToken_StoredTokenIsAcceptedWhenResponsesArriveInReverseOrder(t *testing.T) {
	// given
	useTempRefreshLockDir(t)
	store := &memoryTokenStore{token: expiredToken()}
	const gateways = 8
	server := &previousTokenAuthServer{current: "refresh-0", firstResponseDelay: gateways * responseGap}

	// when
	refreshedCount := refreshFromGateways(t, gateways, store, server.refresh)

	// then
	assert.Equal(t, int32(1), server.calls.Load())
	assert.Equal(t, int32(1), refreshedCount)
	assert.True(t, server.accepts(store.token.RefreshToken),
		"the server does not accept the stored refresh token %s", store.token.RefreshToken)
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

// useShortRefreshLockTimeout shortens the wait for the refresh lock.
func useShortRefreshLockTimeout(t *testing.T) {
	t.Helper()
	previous := refreshLockTimeout
	refreshLockTimeout = 200 * time.Millisecond
	t.Cleanup(func() { refreshLockTimeout = previous })
}

// holdRefreshLock takes the refresh lock of a server, like another gateway
// process that is refreshing its token, until the test ends.
func holdRefreshLock(t *testing.T, dir, serverName string) {
	t.Helper()
	other := flock.New(filepath.Join(dir, serverName+".lock"))
	locked, err := other.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	t.Cleanup(func() { _ = other.Unlock() })
}

func TestRefreshStoredToken_GivesUpWhenLockIsHeldTooLong(t *testing.T) {
	// given
	dir := useTempRefreshLockDir(t)
	useShortRefreshLockTimeout(t)
	holdRefreshLock(t, dir, "atlassian-remote")
	store := &memoryTokenStore{token: expiredToken()}
	server := &rotatingAuthServer{validRefresh: "refresh-0"}

	// when
	_, err := refreshStoredToken(t.Context(), "atlassian-remote", store.load, server.refresh, store.save)

	// then
	require.ErrorContains(t, err,
		"another process still holds the OAuth refresh lock for atlassian-remote, no token request was sent")
	assert.Equal(t, int32(0), server.calls.Load())
	assert.Equal(t, 0, store.saves)
}

func TestRefreshStoredToken_UsesTokenStoredByLockHolderWhenLockWaitEnds(t *testing.T) {
	// given
	dir := useTempRefreshLockDir(t)
	useShortRefreshLockTimeout(t)
	holdRefreshLock(t, dir, "atlassian-remote")
	store := &memoryTokenStore{token: expiredToken()}
	server := &rotatingAuthServer{validRefresh: "refresh-0"}
	holderStored := make(chan error, 1)
	time.AfterFunc(50*time.Millisecond, func() {
		holderStored <- store.save(&oauth2.Token{AccessToken: "access-1", RefreshToken: "refresh-1", Expiry: time.Now().Add(time.Hour)})
	})

	// when
	refreshed, err := refreshStoredToken(t.Context(), "atlassian-remote", store.load, server.refresh, store.save)

	// then
	require.NoError(t, <-holderStored)
	require.NoError(t, err)
	assert.False(t, refreshed)
	assert.Equal(t, int32(0), server.calls.Load())
	assert.Equal(t, 1, store.saves)
	assert.Equal(t, "refresh-1", store.token.RefreshToken)
}

func TestRefreshStoredToken_DoesNotUseStoredTokenWhenContextEndsDuringLockWait(t *testing.T) {
	// given
	dir := useTempRefreshLockDir(t)
	holdRefreshLock(t, dir, "atlassian-remote")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	valid := &oauth2.Token{AccessToken: "access-1", RefreshToken: "refresh-1", Expiry: time.Now().Add(time.Hour)}
	store := &memoryTokenStore{token: valid}
	server := &rotatingAuthServer{validRefresh: "refresh-1"}

	// when
	refreshed, err := refreshStoredToken(ctx, "atlassian-remote", store.load, server.refresh, store.save)

	// then
	require.ErrorContains(t, err, "another process still holds the OAuth refresh lock for atlassian-remote")
	assert.False(t, refreshed)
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
