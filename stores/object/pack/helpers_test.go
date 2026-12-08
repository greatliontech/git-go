package objpack

// SetSyncDirForTest overrides s's post-publication directory-sync hook for unit tests.
func SetSyncDirForTest(s *Store, fn func(string) error) {
	s.syncDir = fn
}
