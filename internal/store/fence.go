package store

import "context"

// WithProjectInputFence orders a project's final publication against committed
// operator sends. It holds no SQLite transaction. The operation must remain
// short and must not call Send or recursively acquire the fence.
func (s *Store) WithProjectInputFence(ctx context.Context, channelID string, operation func() error) error {
	if channelID == "" || operation == nil {
		return ErrInvalid
	}
	if err := s.acquireProjectInputFence(ctx); err != nil {
		return err
	}
	defer s.releaseProjectInputFence()
	return operation()
}

func (s *Store) acquireProjectInputFence(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case s.inputFence <- struct{}{}:
		if err := ctx.Err(); err != nil {
			s.releaseProjectInputFence()
			return err
		}
		return nil
	}
}

func (s *Store) releaseProjectInputFence() {
	<-s.inputFence
}
