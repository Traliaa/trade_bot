package sessions

import (
	"context"
	"time"
)

const positionCacheRefreshInterval = 5 * time.Minute

func (s *UserSession) PositionCacheWorker(ctx context.Context) {
	ticker := time.NewTicker(positionCacheRefreshInterval)
	defer ticker.Stop()

	s.refreshAndRecoverEntries(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.refreshAndRecoverEntries(ctx)
		}
	}
}

func (s *UserSession) refreshAndRecoverEntries(ctx context.Context) {
	if err := s.RefreshPositions(ctx); err != nil {
		return
	}
	recoveryCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	s.recoverEntries(recoveryCtx)
}
