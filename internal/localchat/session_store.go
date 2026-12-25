package localchat

// SessionBinding identifies the enrolled peers, independently of the endpoint
// or per-connection authentication session. Keys are public identity labels.
type SessionBinding struct {
	BodyID  string `json:"body_id"`
	CoreID  string `json:"core_id"`
	BodyKey string `json:"body_key_fingerprint"`
	CoreKey string `json:"core_public_key"`
}

// SessionStore stores only the last confirmed Core conversation ID, not its
// history or unconfirmed requests. Update compares against the previously
// confirmed ID; an empty next ID removes the record.
type SessionStore struct {
	Update func(previous, next string) error
	Close  func()
}
