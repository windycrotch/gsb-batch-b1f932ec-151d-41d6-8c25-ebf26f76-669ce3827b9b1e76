package caller

import (
	"context"
	"testing"
)

func TestFromContextDefault(t *testing.T) {
	if got := FromContext(context.Background()); got != Anonymous {
		t.Fatalf("FromContext(empty) = %q, want %q", got, Anonymous)
	}
	if got := FromContext(nil); got != Anonymous {
		t.Fatalf("FromContext(nil) = %q, want %q", got, Anonymous)
	}
}

func TestWithValueRoundTrip(t *testing.T) {
	ctx := WithValue(context.Background(), "user-42")
	if got := FromContext(ctx); got != "user-42" {
		t.Fatalf("FromContext = %q, want user-42", got)
	}
}

func TestWithValueNormalizesEmpty(t *testing.T) {
	ctx := WithValue(context.Background(), "")
	if got := FromContext(ctx); got != Anonymous {
		t.Fatalf("empty caller normalized to %q, want %q", got, Anonymous)
	}
}
