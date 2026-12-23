package chat

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"goaster/internal/filesync"
	"goaster/internal/protectedfile"
)

const persistentStateLimit = 8 << 20

var persistentJobID = regexp.MustCompile(`^[0-9a-f]{32}$`)

type persistentOrigin struct {
	UserID   int64 `json:"user_id"`
	ChatID   int64 `json:"chat_id"`
	ThreadID int64 `json:"thread_id"`
}

func (o persistentOrigin) valid() bool {
	return o.UserID > 0 && o.ChatID != 0 && o.ThreadID >= 0
}

type persistentJob struct {
	CreatedAt        time.Time        `json:"created_at,omitzero"`
	ID               string           `json:"id"`
	Origin           persistentOrigin `json:"origin"`
	ConversationType string           `json:"conversation_type"`
	Task             string           `json:"task"`
	Work             persistentWork   `json:"work"`
}

func (job persistentJob) created() time.Time {
	if !job.CreatedAt.IsZero() {
		return job.CreatedAt
	}
	// The previous format stored only the deadline, which may be shortened by the provider.
	return job.Work.Deadline.Add(-24 * time.Hour)
}

type persistentStore struct{ directory string }

func (s persistentStore) load(id string) (persistentJob, error) {
	if !persistentJobID.MatchString(id) {
		return persistentJob{}, errors.New("invalid persistent job ID")
	}
	content, err := protectedfile.Read(filepath.Join(s.directory, id+".json"), persistentStateLimit)
	if err != nil {
		return persistentJob{}, fmt.Errorf("load persistent job: %w", err)
	}
	var job persistentJob
	if err := json.Unmarshal(content.Data, &job); err != nil {
		return persistentJob{}, fmt.Errorf("decode persistent job: %w", err)
	}
	if job.ID != id || !job.Origin.valid() || job.Work.Deadline.IsZero() {
		return persistentJob{}, errors.New("invalid persistent job state")
	}
	return job, nil
}

func (s persistentStore) save(job persistentJob, create bool) error {
	if !persistentJobID.MatchString(job.ID) || !job.Origin.valid() || job.Work.Deadline.IsZero() {
		return errors.New("invalid persistent job state")
	}
	encoded, err := json.Marshal(job)
	if err != nil {
		return fmt.Errorf("encode persistent job: %w", err)
	}
	if len(encoded) > persistentStateLimit {
		return errors.New("persistent job exceeds checkpoint size limit")
	}
	path := filepath.Join(s.directory, job.ID+".json")
	if !create {
		// Refuse to overwrite an unrelated, unprotected, or corrupted record.
		current, err := s.load(job.ID)
		if err != nil {
			return err
		}
		if current.Origin != job.Origin {
			return errors.New("persistent job origin changed")
		}
	}
	// Publish only after a complete private write. A crash before publication
	// leaves an ignored staging file, not a partially updated job.
	staging, err := os.CreateTemp(s.directory, ".persistent-*")
	if err != nil {
		return fmt.Errorf("reserve persistent checkpoint: %w", err)
	}
	name := staging.Name()
	defer os.Remove(name)
	if _, err := staging.Write(encoded); err != nil {
		return errors.Join(fmt.Errorf("write persistent checkpoint: %w", err), staging.Close())
	}
	if err := errors.Join(staging.Sync(), staging.Close()); err != nil {
		return fmt.Errorf("sync persistent checkpoint: %w", err)
	}
	if create {
		// A collision cannot replace an existing job.
		err = os.Link(name, path)
	} else {
		err = os.Rename(name, path)
	}
	if err != nil {
		return fmt.Errorf("publish persistent checkpoint: %w", err)
	}
	if err := filesync.DirectoryPath(s.directory); err != nil {
		return fmt.Errorf("sync persistent checkpoint directory: %w", err)
	}
	return nil
}
