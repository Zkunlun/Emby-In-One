package backend

// upstreamAuthSnapshot is one consistent read of an upstream's authentication
// state. UserID and AccessToken are written together by setOnline, so reading
// them separately can pair the user ID of one login with the token of another.
// Every outbound request that needs both must take one snapshot instead.
type upstreamAuthSnapshot struct {
	UserID      string
	AccessToken string
}

// authSnapshot reads UserID and AccessToken under a single RLock.
func (c *UpstreamClient) authSnapshot() upstreamAuthSnapshot {
	auth, _ := c.observedAuthSnapshot()
	return auth
}

func (c *UpstreamClient) observedAuthSnapshot() (upstreamAuthSnapshot, uint64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return upstreamAuthSnapshot{UserID: c.UserID, AccessToken: c.AccessToken}, c.apiObservation
}

// clientUserID returns the upstream's real user ID for single-field reads in
// handlers. Code that needs the user ID and the token together must use
// authSnapshot instead of calling this twice.
func (c *UpstreamClient) clientUserID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.UserID
}

// serverIndexValue returns the upstream's configured index under RLock.
// RemoveUpstream updates surviving clients' ServerIndex when another upstream
// is deleted.
func (c *UpstreamClient) serverIndexValue() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ServerIndex
}

// Login boundaries invalidate auth recovery scheduled by an earlier request.
func (c *UpstreamClient) advanceAuthObservation() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.retired {
		return false
	}
	c.apiObservation++
	return true
}
