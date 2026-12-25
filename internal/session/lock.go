package session

import (
	"errors"
	"fmt"
	"os"

	"github.com/adityaanilraut/theEngine/internal/filelock"
)

var (
	ErrLocked = errors.New("session is already open for writing")
	ErrStale  = errors.New("session changed on disk, reload it before writing")
)

// Acquire holds the session's writer lock until Release or process exit.
// The sidecar inode stays put while checkpoints replace the snapshot.
func (s *Session) Acquire() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock != nil {
		return nil
	}
	if err := s.acquire(); err != nil {
		return err
	}
	// Checkpoint replayed events and discard a possible torn final line
	// before admitting new journal writes.
	if s.journalSize > 0 {
		if err := s.save(); err != nil {
			s.release()
			return err
		}
	}
	return nil
}

func (s *Session) acquire() error {
	if !validID(s.ID) {
		return fmt.Errorf("invalid session id %q", s.ID)
	}
	if err := os.MkdirAll(dir(), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path(s.ID)+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err := filelock.Try(f); err != nil {
		if errors.Is(err, filelock.ErrBusy) {
			err = ErrLocked
		}
		f.Close()
		return fmt.Errorf("session %s: %w", s.ID, err)
	}
	if err := s.checkVersion(); err != nil {
		f.Close()
		return fmt.Errorf("session %s: %w", s.ID, err)
	}
	s.lock = f
	return nil
}

func (s *Session) checkVersion() error {
	snapshot, err := loadMeta(s.ID)
	if os.IsNotExist(err) {
		if s.loaded {
			return ErrStale
		}
	} else if err != nil {
		return err
	} else if !s.loaded || snapshot.Revision != s.Revision {
		return ErrStale
	}
	var size int64
	if stat, err := os.Stat(journalPath(s.ID)); err == nil {
		size = stat.Size()
	} else if !os.IsNotExist(err) {
		return err
	}
	if size != s.journalSize {
		return ErrStale
	}
	return nil
}

func (s *Session) Release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.release()
}

func (s *Session) release() {
	if s.lock != nil {
		s.lock.Close()
		s.lock = nil
	}
}
