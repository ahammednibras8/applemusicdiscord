package main

import (
	"bytes"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"am-discord-bridge/discord"
)

type fakeRPCClient struct {
	loginFn  func() error
	logoutFn func()
	setFn    func(discord.Activity) error
	clearFn  func() error

	loginCalls  int
	logoutCalls int
	setCalls    int
	clearCalls  int
	activities  []discord.Activity
}

func (f *fakeRPCClient) Login() error {
	f.loginCalls++
	if f.loginFn != nil {
		return f.loginFn()
	}
	return nil
}

func (f *fakeRPCClient) Logout() {
	f.logoutCalls++
	if f.logoutFn != nil {
		f.logoutFn()
	}
}

func (f *fakeRPCClient) SetActivity(activity discord.Activity) error {
	f.setCalls++
	f.activities = append(f.activities, activity)
	if f.setFn != nil {
		return f.setFn(activity)
	}
	return nil
}

func (f *fakeRPCClient) ClearActivity() error {
	f.clearCalls++
	if f.clearFn != nil {
		return f.clearFn()
	}
	return nil
}

func setupTestEnv(t *testing.T, start time.Time) (*time.Time, *[]time.Duration, *bytes.Buffer) {
	t.Helper()

	origNow := nowFunc
	origSleep := sleepFunc
	origGetState := getPlayerState
	origGetTrack := getCurrentTrack
	origFetchArtwork := fetchArtworkURL
	origLogOut := log.Writer()

	now := start
	var sleeps []time.Duration
	var logBuf bytes.Buffer

	nowFunc = func() time.Time { return now }
	sleepFunc = func(d time.Duration) {
		sleeps = append(sleeps, d)
		now = now.Add(d)
	}
	fetchArtworkURL = func(artist, album string) (string, error) {
		return "https://example.com/art.jpg", nil
	}
	log.SetOutput(&logBuf)

	t.Cleanup(func() {
		nowFunc = origNow
		sleepFunc = origSleep
		getPlayerState = origGetState
		getCurrentTrack = origGetTrack
		fetchArtworkURL = origFetchArtwork
		log.SetOutput(origLogOut)
	})

	return &now, &sleeps, &logBuf
}

func newTestBridge(client rpcClient) *Bridge {
	return &Bridge{
		cache:     NewArtworkCache(),
		client:    client,
		lastState: StateNotRunning,
	}
}

func TestUpdatePresenceReconnectsAndRetriesOnIPCError(t *testing.T) {
	_, sleeps, logBuf := setupTestEnv(t, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))

	brokenPipe := errors.New("write unix -> /tmp/discord-ipc-0: write: broken pipe")
	client := &fakeRPCClient{}
	client.setFn = func(a discord.Activity) error {
		if client.setCalls == 1 {
			return brokenPipe
		}
		return nil
	}

	bridge := newTestBridge(client)
	if err := bridge.Connect(); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	track := &Track{Name: "Track A", Artist: "Artist A", Album: "Album A", Duration: 180, PlayerPosition: 10}
	if err := bridge.UpdatePresence(track, StatePlaying); err != nil {
		t.Fatalf("expected UpdatePresence to recover via reconnect, got %v", err)
	}

	if client.logoutCalls != 1 {
		t.Fatalf("expected 1 logout before reconnect, got %d", client.logoutCalls)
	}
	if client.loginCalls != 2 {
		t.Fatalf("expected initial login + 1 reconnect login, got %d", client.loginCalls)
	}
	if client.setCalls != 2 {
		t.Fatalf("expected 1 failed + 1 retried SetActivity, got %d", client.setCalls)
	}
	if len(*sleeps) != 0 {
		t.Fatalf("expected immediate first reconnect without sleep, got %v", *sleeps)
	}
	if !bridge.IsConnected() {
		t.Fatalf("expected bridge to remain connected after recovery")
	}
	if bridge.ShouldUpdate(track, StatePlaying) {
		t.Fatalf("expected track to be marked handled after successful retry")
	}
	if !strings.Contains(logBuf.String(), "Now playing: Track A") {
		t.Fatalf("expected success log after retry, got: %s", logBuf.String())
	}
}

func TestUpdatePresenceFailureInvalidatesAndRespectsBackoff(t *testing.T) {
	now, sleeps, logBuf := setupTestEnv(t, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))

	brokenPipe := errors.New("write: broken pipe")
	connectErr := errors.New("Discord IPC socket not found")
	client := &fakeRPCClient{}
	client.setFn = func(a discord.Activity) error {
		if client.setCalls == 1 {
			return brokenPipe
		}
		return nil
	}
	client.loginFn = func() error {
		if client.loginCalls == 1 {
			return nil
		}
		if client.loginCalls <= 1+MaxReconnectAttempts {
			return connectErr
		}
		return nil
	}

	bridge := newTestBridge(client)
	if err := bridge.Connect(); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	track := &Track{Name: "Track A", Artist: "Artist A", Album: "Album A", Duration: 180, PlayerPosition: 0}
	getPlayerState = func() (PlayerState, error) { return StatePlaying, nil }
	getCurrentTrack = func() (*Track, error) { return track, nil }

	pollAndUpdate(bridge)

	if bridge.IsConnected() {
		t.Fatalf("expected bridge to be disconnected after failed reconnects")
	}
	if !bridge.ShouldUpdate(track, StatePlaying) {
		t.Fatalf("expected failed track not to be marked handled")
	}
	if bridge.LastState() != StateNotRunning {
		t.Fatalf("expected lastState reset to StateNotRunning, got %v", bridge.LastState())
	}
	if strings.Contains(logBuf.String(), "Now playing") {
		t.Fatalf("expected no success log on failed update, got: %s", logBuf.String())
	}
	if len(*sleeps) != 2 || (*sleeps)[0] != 1*time.Second || (*sleeps)[1] != 2*time.Second {
		t.Fatalf("expected bounded sleeps [1s 2s], got %v", *sleeps)
	}

	// Still within backoff window (4s after last failed attempt at +3s).
	loginCallsBefore := client.loginCalls
	*now = now.Add(2 * time.Second)
	pollAndUpdate(bridge)
	if client.loginCalls != loginCallsBefore {
		t.Fatalf("expected poll during backoff window to skip Login")
	}

	// Advance past backoff window -> reconnects and retries the exact same track.
	*now = now.Add(3 * time.Second)
	pollAndUpdate(bridge)
	if !bridge.IsConnected() {
		t.Fatalf("expected bridge to reconnect after backoff expires")
	}
	if client.loginCalls != loginCallsBefore+1 {
		t.Fatalf("expected 1 reconnect login after backoff, got %d", client.loginCalls-loginCallsBefore)
	}
	if client.setCalls != 2 {
		t.Fatalf("expected retried SetActivity after reconnect, got %d calls", client.setCalls)
	}
	if bridge.ShouldUpdate(track, StatePlaying) {
		t.Fatalf("expected track marked handled after successful retry")
	}

	// Subsequent poll with same track must not resend.
	pollAndUpdate(bridge)
	if client.setCalls != 2 {
		t.Fatalf("expected no duplicate SetActivity for unchanged track, got %d", client.setCalls)
	}
}

func TestUpdatePresenceRetryInvalidatesWhenSetActivityKeepsFailing(t *testing.T) {
	_, sleeps, _ := setupTestEnv(t, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))

	brokenPipe := errors.New("write: broken pipe")
	client := &fakeRPCClient{
		setFn: func(a discord.Activity) error { return brokenPipe },
	}

	bridge := newTestBridge(client)
	if err := bridge.Connect(); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	track := &Track{Name: "Track B", Artist: "Artist B", Album: "Album B", Duration: 200, PlayerPosition: 5}
	err := bridge.UpdatePresence(track, StatePlaying)
	if !errors.Is(err, brokenPipe) {
		t.Fatalf("expected broken pipe error, got %v", err)
	}
	if bridge.IsConnected() {
		t.Fatalf("expected bridge disconnected after exhausting retries")
	}
	if client.setCalls != 1+MaxReconnectAttempts {
		t.Fatalf("expected %d SetActivity calls, got %d", 1+MaxReconnectAttempts, client.setCalls)
	}
	if !bridge.ShouldUpdate(track, StatePlaying) {
		t.Fatalf("expected track not marked handled after failed retries")
	}
	if len(*sleeps) != 2 || (*sleeps)[0] != 1*time.Second || (*sleeps)[1] != 2*time.Second {
		t.Fatalf("expected sleeps [1s 2s], got %v", *sleeps)
	}
}

func TestClearPresenceFailureAndRecovery(t *testing.T) {
	now, _, logBuf := setupTestEnv(t, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))

	brokenPipe := errors.New("write: broken pipe")
	client := &fakeRPCClient{}
	client.clearFn = func() error { return brokenPipe }
	client.loginFn = func() error {
		if client.loginCalls == 1 {
			return nil
		}
		return errors.New("socket missing")
	}

	bridge := newTestBridge(client)
	if err := bridge.Connect(); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	track := &Track{Name: "Track A", Artist: "Artist A", Album: "Album A", Duration: 180, PlayerPosition: 0}
	if err := bridge.UpdatePresence(track, StatePlaying); err != nil {
		t.Fatalf("UpdatePresence failed: %v", err)
	}

	getPlayerState = func() (PlayerState, error) { return StatePaused, nil }
	pollAndUpdate(bridge)

	if bridge.IsConnected() {
		t.Fatalf("expected bridge disconnected after ClearActivity failure")
	}
	if bridge.LastState() != StateNotRunning {
		t.Fatalf("expected lastState reset instead of StatePaused, got %v", bridge.LastState())
	}
	if strings.Contains(logBuf.String(), "Cleared Discord presence") {
		t.Fatalf("expected no clear success log on failure, got: %s", logBuf.String())
	}

	// Allow reconnect and verify ClearPresence logs success only after succeeding.
	client.loginFn = nil
	client.clearFn = func() error {
		if client.clearCalls == 2 {
			return brokenPipe
		}
		return nil
	}
	*now = now.Add(10 * time.Second)
	pollAndUpdate(bridge)

	if !bridge.IsConnected() {
		t.Fatalf("expected bridge connected after retry recovery")
	}
	if bridge.LastState() != StatePaused {
		t.Fatalf("expected lastState StatePaused after successful clear, got %v", bridge.LastState())
	}
	if !strings.Contains(logBuf.String(), "Cleared Discord presence") {
		t.Fatalf("expected clear success log after recovery, got: %s", logBuf.String())
	}
}

func TestClearPresenceWhenDisconnectedNoSuccessLog(t *testing.T) {
	_, _, logBuf := setupTestEnv(t, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))

	client := &fakeRPCClient{}
	bridge := newTestBridge(client)

	if err := bridge.ClearPresence(); err != nil {
		t.Fatalf("expected nil when already disconnected, got %v", err)
	}
	if client.clearCalls != 0 {
		t.Fatalf("expected ClearActivity not called while disconnected")
	}
	if strings.Contains(logBuf.String(), "Cleared Discord presence") {
		t.Fatalf("expected no clear success log while disconnected, got: %s", logBuf.String())
	}
}

func TestConnectBackoffCapsAtMaxBackoff(t *testing.T) {
	now, _, _ := setupTestEnv(t, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))

	client := &fakeRPCClient{
		loginFn: func() error { return errors.New("socket missing") },
	}
	bridge := newTestBridge(client)

	expected := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		32 * time.Second,
		60 * time.Second,
		60 * time.Second,
	}

	for i, delay := range expected {
		if err := bridge.Connect(); err == nil {
			t.Fatalf("attempt %d: expected Connect error", i+1)
		}
		calls := client.loginCalls
		*now = now.Add(delay - time.Millisecond)
		if err := bridge.Connect(); err == nil {
			t.Fatalf("attempt %d: expected backoff error", i+1)
		}
		if client.loginCalls != calls {
			t.Fatalf("attempt %d: expected Login skipped during %v backoff", i+1, delay)
		}
		*now = now.Add(time.Millisecond)
	}
}

func TestPollAndUpdateDisconnectResyncsSameTrack(t *testing.T) {
	now, _, _ := setupTestEnv(t, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))

	trackA := &Track{Name: "Track A", Artist: "Artist A", Album: "Album A", Duration: 180, PlayerPosition: 0}
	trackB := &Track{Name: "Track B", Artist: "Artist B", Album: "Album B", Duration: 180, PlayerPosition: 0}
	currentTrack := trackA

	client := &fakeRPCClient{}
	failReconnect := false
	client.loginFn = func() error {
		if failReconnect {
			return errors.New("discord restarting")
		}
		return nil
	}

	bridge := newTestBridge(client)
	getPlayerState = func() (PlayerState, error) { return StatePlaying, nil }
	getCurrentTrack = func() (*Track, error) { return currentTrack, nil }

	pollAndUpdate(bridge)
	if client.setCalls != 1 {
		t.Fatalf("expected Track A sent once, got %d", client.setCalls)
	}

	// Track B hits broken pipe and reconnect fails.
	currentTrack = trackB
	failReconnect = true
	client.setFn = func(a discord.Activity) error { return errors.New("write: broken pipe") }
	pollAndUpdate(bridge)

	if bridge.IsConnected() {
		t.Fatalf("expected bridge disconnected after Track B failure")
	}

	// Discord restarts and user returns to Track A: must resend Track A.
	currentTrack = trackA
	failReconnect = false
	client.setFn = nil
	*now = now.Add(10 * time.Second)
	pollAndUpdate(bridge)

	if !bridge.IsConnected() {
		t.Fatalf("expected bridge reconnected")
	}
	if got := client.activities[len(client.activities)-1].Details; got != "Track A" {
		t.Fatalf("expected Track A resent after reconnect, got %q", got)
	}
}
