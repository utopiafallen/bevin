package agent

// ConversationStateVersion returns the conversation's monotonic state version
// (store.StateVersion) for the client's snapshot freshness gate.
func (a *Agent) ConversationStateVersion(handle, convID string) (int, error) {
	us, err := a.userStore(handle)
	if err != nil {
		return 0, err
	}
	return us.StateVersion(convID)
}
