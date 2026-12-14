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

			require.NoError(t, ap.ForceRefreshChannels(t.Context()))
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
