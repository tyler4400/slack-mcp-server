package provider

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/provider/edge"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/time/rate"
)

type pagedChannelClient struct {
	SlackAPI
	cursors       []string
	secondPageErr error
}

func (c *pagedChannelClient) GetConversationsContext(_ context.Context, params *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
	c.cursors = append(c.cursors, params.Cursor)
	var ch slack.Channel
	switch params.Cursor {
	case "":
		ch.ID, ch.NameNormalized = "C1", "first"
		return []slack.Channel{ch}, "page2", nil
	case "page2":
		if c.secondPageErr != nil {
			return nil, "", c.secondPageErr
		}
		// Filtering archived conversations can leave a page empty.
		return nil, "page3", nil
	case "page3":
		ch.ID, ch.NameNormalized = "C3", "last"
		return []slack.Channel{ch}, "", nil
	default:
		return nil, "", errors.New("unexpected cursor")
	}
}

func newChannelRefreshProvider(t *testing.T, client SlackAPI) *ApiProvider {
	t.Helper()
	ap := newTestApiProvider(client, &UsersCache{Users: map[string]slack.User{
		"U1": {ID: "U1", Name: "alice", RealName: "Alice"},
	}})
	ap.channelsCachePath = filepath.Join(t.TempDir(), "channels.json")
	ap.rateLimiter = rate.NewLimiter(rate.Inf, 1)
	ap.cacheTTL = time.Hour
	ap.channelsSnapshot.Store(&ChannelsCache{})
	return ap
}

func TestUnitChannelRefreshPaginationFailureKeepsCache(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"rate limited", &slack.RateLimitedError{RetryAfter: time.Minute}},
		{"API error", errors.New("page unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &pagedChannelClient{secondPageErr: tc.err}
			ap := newChannelRefreshProvider(t, client)
			// Force refresh skips the initial cache read. Even an expired
			// file must be restored when the second API call fails.
			original := []byte(`[{"id":"C0","name":"#old"},{"id":"D1","im":true,"user":"U1","name":"@stale"}]`)
			require.NoError(t, os.WriteFile(ap.channelsCachePath, original, 0600))
			old := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
			require.NoError(t, os.Chtimes(ap.channelsCachePath, old, old))

			// The failure is reported, so a channel lookup can say the
			// refresh failed rather than that the channel does not exist.
			require.ErrorIs(t, ap.ForceRefreshChannels(t.Context()), tc.err)
			require.Equal(t, []string{"", "page2"}, client.cursors)
			got, err := os.ReadFile(ap.channelsCachePath)
			require.NoError(t, err)
			require.Equal(t, original, got)
			info, err := os.Stat(ap.channelsCachePath)
			require.NoError(t, err)
			require.True(t, info.ModTime().Equal(old), "failure must not extend TTL")
			require.True(t, ap.channelsReady.Load())
			snapshot := ap.ProvideChannelsMaps()
			require.Len(t, snapshot.Channels, 2)
			require.Equal(t, "#old", snapshot.Channels["C0"].Name)
			require.Equal(t, "@alice", snapshot.Channels["D1"].Name)
			require.Equal(t, map[string]string{"#old": "C0", "@alice": "D1"}, snapshot.ChannelsInv)
			require.NotContains(t, snapshot.Channels, "C1")
			require.False(t, ap.refreshingChannels.Load())
		})
	}
}

func TestUnitChannelRefreshPaginationFailureWithoutUsableCache(t *testing.T) {
	for name, data := range map[string]string{
		"absent": "", "empty": "[]", "null": "null", "truncated": `[{"id":"C0"}`,
	} {
		t.Run(name, func(t *testing.T) {
			pageErr := &slack.RateLimitedError{RetryAfter: time.Minute}
			client := &pagedChannelClient{secondPageErr: pageErr}
			ap := newChannelRefreshProvider(t, client)
			if data != "" {
				require.NoError(t, os.WriteFile(ap.channelsCachePath, []byte(data), 0600))
			}
			before := ap.ProvideChannelsMaps()
			require.ErrorIs(t, ap.RefreshChannels(t.Context()), pageErr)
			require.Equal(t, []string{"", "page2"}, client.cursors)
			require.Same(t, before, ap.ProvideChannelsMaps())
			require.False(t, ap.channelsReady.Load())
			if data == "" {
				require.NoFileExists(t, ap.channelsCachePath)
			} else {
				got, err := os.ReadFile(ap.channelsCachePath)
				require.NoError(t, err)
				require.Equal(t, data, string(got))
			}
		})
	}
}

func TestUnitGetChannelsPaginationFailureKeepsInMemorySnapshot(t *testing.T) {
	client := &pagedChannelClient{secondPageErr: errors.New("page unavailable")}
	ap := newChannelRefreshProvider(t, client)
	before := &ChannelsCache{Channels: map[string]Channel{"C0": {ID: "C0", Name: "#old"}}}
	ap.channelsSnapshot.Store(before)
	ap.channelsReady.Store(true)
	require.Empty(t, ap.GetChannels(t.Context(), AllChanTypes))
	require.Empty(t, ap.GetChannelsType(t.Context(), "public_channel"))
	require.Same(t, before, ap.ProvideChannelsMaps())
	require.True(t, ap.channelsReady.Load())
	require.NoFileExists(t, ap.channelsCachePath)
}

func TestUnitChannelRefreshCompletePaginationUpdatesCache(t *testing.T) {
	client := &pagedChannelClient{}
	ap := newChannelRefreshProvider(t, client)
	require.NoError(t, os.WriteFile(ap.channelsCachePath, []byte(`[{"id":"C0","name":"#old"}]`), 0600))
	require.NoError(t, ap.RefreshChannels(t.Context()))
	require.Contains(t, ap.ProvideChannelsMaps().Channels, "C0")
	require.Empty(t, client.cursors)

	require.NoError(t, ap.ForceRefreshChannels(t.Context()))
	require.Equal(t, []string{"", "page2", "page3"}, client.cursors)
	snapshot := ap.ProvideChannelsMaps()
	require.Equal(t, map[string]string{"#first": "C1", "#last": "C3"}, snapshot.ChannelsInv)
	require.Len(t, snapshot.Channels, 2)
	data, err := os.ReadFile(ap.channelsCachePath)
	require.NoError(t, err)
	var stored []Channel
	require.NoError(t, json.Unmarshal(data, &stored))
	require.ElementsMatch(t, []Channel{snapshot.Channels["C1"], snapshot.Channels["C3"]}, stored)
}

type userRefreshClient struct {
	SlackAPI
	listErr, bootErr error
	lookups          []string
}

func (c *userRefreshClient) GetUsersContext(context.Context, ...slack.GetUsersOption) ([]slack.User, error) {
	return []slack.User{{ID: "U1", Name: "new"}}, c.listErr
}

func (c *userRefreshClient) ClientUserBoot(context.Context) (*edge.ClientUserBootResponse, error) {
	return &edge.ClientUserBootResponse{IMs: []edge.IM{
		{User: "U1", IsShared: true}, {User: "U2", IsExtShared: true},
	}}, c.bootErr
}

func (c *userRefreshClient) GetUsersInfo(ids ...string) (*[]slack.User, error) {
	c.lookups = append(c.lookups, ids...)
	return &[]slack.User{{ID: "U2", Name: "external"}}, nil
}

func TestUnitUserRefreshFailureKeepsCache(t *testing.T) {
	failure := errors.New("incomplete user list")
	for name, client := range map[string]*userRefreshClient{
		"partial users with error": {listErr: failure},
		"Slack Connect failed":     {bootErr: failure},
	} {
		t.Run(name, func(t *testing.T) {
			ap := newTestApiProvider(client, &UsersCache{})
			ap.usersCachePath = filepath.Join(t.TempDir(), "users.json")
			original := []byte(`[{"id":"U0","name":"old"}]`)
			require.NoError(t, os.WriteFile(ap.usersCachePath, original, 0600))
			require.NoError(t, ap.RefreshUsers(t.Context()))
			before := ap.ProvideUsersMap()
			require.ErrorIs(t, ap.ForceRefreshUsers(t.Context()), failure)
			require.Same(t, before, ap.ProvideUsersMap())
			require.True(t, ap.usersReady.Load())
			data, err := os.ReadFile(ap.usersCachePath)
			require.NoError(t, err)
			require.Equal(t, original, data)
		})
	}
}

func TestUnitUserRefreshIncludesSlackConnect(t *testing.T) {
	client := &userRefreshClient{}
	ap := newTestApiProvider(client, &UsersCache{})
	ap.usersCachePath = filepath.Join(t.TempDir(), "users.json")

	require.NoError(t, ap.ForceRefreshUsers(t.Context()))
	require.Equal(t, []string{"U2"}, client.lookups)
	require.Equal(t, map[string]string{"new": "U1", "external": "U2"}, ap.ProvideUsersMap().UsersInv)
	data, err := os.ReadFile(ap.usersCachePath)
	require.NoError(t, err)
	var stored []slack.User
	require.NoError(t, json.Unmarshal(data, &stored))
	require.Len(t, stored, 2)
	require.Equal(t, "U1", stored[0].ID)
	require.Equal(t, "U2", stored[1].ID)
}

func TestUnitAppendStandardConversations(t *testing.T) {
	refused := slack.SlackErrorResponse{Err: "enterprise_is_restricted"}
	rateLimited := &slack.RateLimitedError{RetryAfter: time.Minute}
	edgeOnly := func() ([]slack.Channel, map[string]struct{}) {
		var ch slack.Channel
		ch.ID = "D1"
		return []slack.Channel{ch}, map[string]struct{}{"D1": {}}
	}
	pages := func(errs map[string]error) listConversationsFunc {
		return func(_ context.Context, params *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
			if err := errs[params.Cursor]; err != nil {
				return nil, "", err
			}
			var a, b slack.Channel
			if params.Cursor == "" {
				a.ID, b.ID = "C1", "D1" // D1 is already known from edge
				return []slack.Channel{a, b}, "page2", nil
			}
			a.ID = "C2"
			return []slack.Channel{a}, "", nil
		}
	}
	ids := func(channels []slack.Channel) (res []string) {
		for _, ch := range channels {
			res = append(res, ch.ID)
		}
		return res
	}

	t.Run("all pages merged without duplicates", func(t *testing.T) {
		channels, seen := edgeOnly()
		got, err := appendStandardConversations(t.Context(), channels, seen,
			&slack.GetConversationsParameters{}, pages(nil), zap.NewNop())
		require.NoError(t, err)
		require.Equal(t, []string{"D1", "C1", "C2"}, ids(got))
	})

	// Listed independently of production code, so a swapped code is caught.
	expectedRefusals := []string{
		"enterprise_is_restricted", "not_allowed_token_type", "team_access_not_granted",
		"missing_scope", "no_permission", "access_denied",
	}
	require.Len(t, conversationsListRefusals, len(expectedRefusals))
	for _, code := range expectedRefusals {
		t.Run("first page "+code+" keeps edge results", func(t *testing.T) {
			channels, seen := edgeOnly()
			firstPageErr := map[string]error{"": slack.SlackErrorResponse{Err: code}}
			got, err := appendStandardConversations(t.Context(), channels, seen,
				&slack.GetConversationsParameters{}, pages(firstPageErr), zap.NewNop())
			require.NoError(t, err)
			require.Equal(t, []string{"D1"}, ids(got))
		})
	}

	for name, tc := range map[string]struct {
		cursor string
		err    error
	}{
		"first page rate limited":        {"", rateLimited},
		"first page network error":       {"", errors.New("TLS handshake timeout")},
		"first page HTTP 500":            {"", slack.StatusCodeError{Code: 500, Status: "500 Internal Server Error"}},
		"first page internal_error":      {"", slack.SlackErrorResponse{Err: "internal_error"}},
		"first page service_unavailable": {"", slack.SlackErrorResponse{Err: "service_unavailable"}},
		"first page invalid_auth":        {"", slack.SlackErrorResponse{Err: "invalid_auth"}},
		"later page refused":             {"page2", refused},
	} {
		t.Run(name+" fails the listing", func(t *testing.T) {
			channels, seen := edgeOnly()
			got, err := appendStandardConversations(t.Context(), channels, seen,
				&slack.GetConversationsParameters{}, pages(map[string]error{tc.cursor: tc.err}), zap.NewNop())
			// SlackErrorResponse is not comparable, so match by message.
			require.ErrorContains(t, err, tc.err.Error())
			require.Nil(t, got)
		})
	}
}

// failingAfterCacheWrite stands in for another process that writes the shared
// cache file while this process is still fetching, after which the fetch fails.
type failingAfterCacheWrite struct {
	SlackAPI
	cachePath string
	err       error
}

func (c *failingAfterCacheWrite) GetConversationsContext(context.Context, *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
	if err := os.WriteFile(c.cachePath, []byte(`[{"id":"C0","name":"#other"}]`), 0600); err != nil {
		return nil, "", err
	}
	return nil, "", c.err
}

func TestUnitChannelStartupUsesCacheWrittenDuringFailedFetch(t *testing.T) {
	client := &failingAfterCacheWrite{err: &slack.RateLimitedError{RetryAfter: time.Minute}}
	ap := newChannelRefreshProvider(t, client)
	client.cachePath = ap.channelsCachePath

	require.NoError(t, ap.RefreshChannels(t.Context()), "boot must not fail when a usable cache appeared")
	require.True(t, ap.channelsReady.Load())
	require.Equal(t, map[string]string{"#other": "C0"}, ap.ProvideChannelsMaps().ChannelsInv)

	// A forced refresh still reports the same failure.
	require.ErrorIs(t, ap.ForceRefreshChannels(t.Context()), client.err)
}

func TestUnitChannelStartupFailsWhenNoCacheAppeared(t *testing.T) {
	pageErr := errors.New("page unavailable")
	ap := newChannelRefreshProvider(t, &pagedChannelClient{secondPageErr: pageErr})
	// Ready from an earlier refresh, but the cache file is gone: nothing was
	// written meanwhile, so the failure must not pass for a fallback.
	ap.channelsReady.Store(true)
	require.ErrorIs(t, ap.RefreshChannels(t.Context()), pageErr)
}
