package review

import "context"

// ClaimForTest applies the launch rules and claims one review without running it, marking it
// active. ReleaseForTest marks it finished. Only compiled into tests.
func (s *Service) ClaimForTest(ctx context.Context) (*Review, error) {
	ok, prioOnly := s.canClaim()
	if !ok {
		return nil, nil
	}
	r, err := s.store.claim(ctx, prioOnly)
	if r != nil {
		s.mu.Lock()
		s.active[r.ID] = func() {}
		s.mu.Unlock()
	}
	return r, err
}

func (s *Service) ReleaseForTest(id string) {
	s.mu.Lock()
	delete(s.active, id)
	s.mu.Unlock()
}
