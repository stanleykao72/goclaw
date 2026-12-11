package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/nextlevelbuilder/goclaw/internal/providers"
)

// G19: makeUpdateMetadata is the only path that writes the session to the DB
// (sessions.Save). It used to drop Save's error and always return nil, so a
// failed write (foreign key, lost connection) was invisible to both callers
// that log it (FinalizeStage and the budget-stop save).
type failingSaveStore struct {
	*nopSessionStore
	err error
}

func (s *failingSaveStore) Save(context.Context, string) error { return s.err }

func TestMakeUpdateMetadataReturnsTheSaveError(t *testing.T) {
	want := errors.New("save failed")
	loop := &Loop{sessions: &failingSaveStore{nopSessionStore: &nopSessionStore{}, err: want}, provider: &stubProvider{}, model: "m"}
	req := &RunRequest{SessionKey: "k", Channel: "c"}
	err := loop.makeUpdateMetadata(req)(context.Background(), "k", providers.Usage{}, providers.Usage{}, 3)
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want the Save error", err)
	}
}

func TestMakeUpdateMetadataReturnsNilWhenSaveSucceeds(t *testing.T) {
	loop := &Loop{sessions: &failingSaveStore{nopSessionStore: &nopSessionStore{}}, provider: &stubProvider{}, model: "m"}
	if err := loop.makeUpdateMetadata(&RunRequest{SessionKey: "k"})(context.Background(), "k", providers.Usage{}, providers.Usage{}, 3); err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
}
