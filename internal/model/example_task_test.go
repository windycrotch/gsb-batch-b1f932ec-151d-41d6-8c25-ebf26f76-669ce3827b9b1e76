package model

import "testing"

func TestExampleTaskTableName(t *testing.T) {
	if got := (ExampleTask{}).TableName(); got != "example_tasks" {
		t.Fatalf("TableName() = %q, want example_tasks", got)
	}
}

func TestOutboxStatusConstants(t *testing.T) {
	if OutboxStatusPending != "pending" || OutboxStatusEnqueued != "enqueued" {
		t.Fatalf("unexpected outbox status constants: %q %q", OutboxStatusPending, OutboxStatusEnqueued)
	}
}
