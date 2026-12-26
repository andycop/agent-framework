package jobstore

// Running makes a runner's scope one that has its session already, for tests
// of what a runner in the middle of its work may do.
func (s *Scope) Running() *Scope {
	s.took = true
	return s
}

// Most sets how much a job may write in all, for a test that would otherwise
// have to write that much.
func (s *Scope) Most(bytes int) *Scope {
	s.most = bytes
	return s
}

// JobBytes is what it is unless set.
const JobBytes = maxJobBytes
