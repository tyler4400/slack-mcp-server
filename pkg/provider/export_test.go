package provider

// NewFixtureProvider supplies the server's external protocol tests with an
// in-memory Slack API and cache snapshots, without running authentication.
func NewFixtureProvider(client SlackAPI, users *UsersCache, channels *ChannelsCache) *ApiProvider {
	ap := newTestApiProvider(client, users)
	ap.transport = "http"
	ap.channelsSnapshot.Store(channels)
	ap.SkipCache()
	return ap
}
