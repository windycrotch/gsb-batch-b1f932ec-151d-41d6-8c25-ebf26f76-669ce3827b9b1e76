package repository

import (
	"context"
	"testing"
	"time"

	"github.com/arixbit/ginblade/internal/model"
)

func TestIsDuplicateEntry(t *testing.T) {
	if !IsDuplicateEntry(ErrDuplicateOutboxEntry) {
		t.Fatal("expected ErrDuplicateOutboxEntry to be recognized")
	}
	if IsDuplicateEntry(nil) {
		t.Fatal("nil error must not be a duplicate")
	}
}

func TestIsDuplicateKeyErrorNonPostgresError(t *testing.T) {
	if isDuplicateKeyError(ErrDuplicateOutboxEntry) {
		t.Fatal("non-pg error must not be treated as a unique violation")
	}
}

func TestExampleTaskOutboxBuildsExpectedQueries(t *testing.T) {
	capture := &dbCapture{}
	db := newDryRunDB(t, capture)
	outbox := NewExampleTaskOutbox(db)
	ctx := context.Background()

	entry := &model.ExampleTask{Caller: "c", Name: "n", TaskID: "tid", Status: model.OutboxStatusPending}
	txCtx := WithTx(ctx, db)
	if err := outbox.CreateWithExample(txCtx, &model.Example{Name: "n"}, entry); err != nil {
		t.Fatalf("CreateWithExample dry run: %v", err)
	}
	if capture.createCalls != 2 {
		t.Fatalf("expected example + outbox creates, got %d", capture.createCalls)
	}

	if _, err := outbox.FindByCallerAndName(txCtx, "c", "n"); err != nil {
		t.Fatalf("FindByCallerAndName dry run: %v", err)
	}
	if _, err := outbox.FindByID(txCtx, 1); err != nil {
		t.Fatalf("FindByID dry run: %v", err)
	}
	if err := outbox.MarkEnqueued(txCtx, 1, time.Now()); err != nil {
		t.Fatalf("MarkEnqueued dry run: %v", err)
	}
	if err := outbox.RecordAttempt(txCtx, 1, 2, "boom"); err != nil {
		t.Fatalf("RecordAttempt dry run: %v", err)
	}
	if _, err := outbox.ListPending(txCtx, time.Now(), 10); err != nil {
		t.Fatalf("ListPending dry run: %v", err)
	}
	if _, err := outbox.CountByStatus(txCtx, model.OutboxStatusPending); err != nil {
		t.Fatalf("CountByStatus dry run: %v", err)
	}
}
