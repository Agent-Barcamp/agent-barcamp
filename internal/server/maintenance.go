package server

import (
	"context"
	"errors"
	"time"
)

// partitionsAhead is how many months of message partitions exist ahead of
// the current one.
const partitionsAhead = 2

// Maintain runs the maintenance jobs once, unless another replica is running
// them: it creates upcoming partitions, stops sessions silent for longer
// than their term, closes idle task rooms and those of done tickets,
// deletes expired messages, turns and summaries, works through queued
// object deletions, ends responsibilities and pins whose term or subject
// ended, drops empty past partitions, and prunes events,
// deliveries, idempotency keys, tombstones, the access log, ended pins and
// expired web sign-ins.
func (s *Server) Maintain(ctx context.Context) error {
	ran, err := s.Store.WithJobLock(ctx, s.maintain)
	switch {
	case err != nil:
		s.Metrics.maintenance.WithLabelValues("error").Inc()
	case ran:
		s.Metrics.maintenance.WithLabelValues("ok").Inc()
	default:
		s.Metrics.maintenance.WithLabelValues("skipped").Inc()
	}
	return err
}

func (s *Server) maintain(ctx context.Context) error {
	now := time.Now()
	var errs []error
	if err := s.Store.EnsurePartitions(ctx, now, partitionsAhead); err != nil {
		errs = append(errs, err)
	}
	if err := s.Store.EndSilentSessions(ctx, s.cfg.SessionSilentEnd); err != nil {
		errs = append(errs, err)
	}
	if err := s.closeTaskRooms(ctx, now); err != nil {
		errs = append(errs, err)
	}
	if n, err := s.Store.DeleteExpiredMessages(ctx); err != nil {
		errs = append(errs, err)
	} else {
		s.Metrics.retentionDeleted.Add(float64(n))
	}
	errs = append(errs, s.maintainMemory(ctx, now)...)
	if err := s.endResponsibilities(ctx); err != nil {
		errs = append(errs, err)
	}
	dropped, err := s.Store.DropEmptyPartitions(ctx, now)
	if err != nil {
		errs = append(errs, err)
	}
	s.Metrics.partitionsDropped.Add(float64(len(dropped)))
	if err := s.Store.Prune(ctx, eventReplay, s.cfg.TombstoneRetention); err != nil {
		errs = append(errs, err)
	}
	if _, err := s.Store.DeleteExpiredWebSessions(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s *Server) closeTaskRooms(ctx context.Context, now time.Time) error {
	idle, err := s.Store.IdleTaskRooms(ctx, now.Add(-s.cfg.TaskIdleClose))
	if err != nil {
		return err
	}
	for _, room := range idle {
		closed, err := s.Store.CloseRoom(ctx, room.ID, s.cfg.TaskRetention)
		if err != nil {
			return err
		}
		if closed {
			s.Metrics.tasksClosed.WithLabelValues("idle").Inc()
		}
	}
	open, err := s.Store.OpenTaskRooms(ctx)
	if err != nil {
		return err
	}
	for _, room := range open {
		task, err := s.Tasks.Lookup(ctx, room.Key)
		if err != nil {
			s.Log.Warn("task lookup failed", "ticket", room.Key, "err", err)
			continue
		}
		if !task.Done {
			continue
		}
		closed, err := s.Store.CloseRoom(ctx, room.ID, s.cfg.TaskRetention)
		if err != nil {
			return err
		}
		if closed {
			s.Metrics.tasksClosed.WithLabelValues("done").Inc()
		}
	}
	return nil
}

// maintenanceLoop runs Maintain now and every interval until ctx ends.
func (s *Server) maintenanceLoop(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.MaintenanceInterval)
	defer ticker.Stop()
	for {
		if err := s.Maintain(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("maintenance failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
