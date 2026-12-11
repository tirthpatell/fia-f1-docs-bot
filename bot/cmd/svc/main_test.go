package main

import (
	"context"
	"testing"
	"time"
)

func TestFinishContext(t *testing.T) {
	type key struct{}
	parent, cancelParent := context.WithCancel(context.WithValue(context.Background(), key{}, "v"))
	defer cancelParent()

	ctx, cancel := finishContext(parent, 150*time.Millisecond)
	defer cancel()
	if ctx.Value(key{}) != "v" {
		t.Error("the context should keep its parent's values")
	}

	// A shutdown (parent cancelled) does not stop the work at once ...
	cancelParent()
	select {
	case <-ctx.Done():
		t.Fatal("cancelled together with its parent")
	case <-time.After(30 * time.Millisecond):
	}
	// ... but it does once the grace period is over
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("still running long after the grace period")
	}

	// The returned function ends it straight away
	ctx, cancel = finishContext(context.Background(), time.Hour)
	cancel()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not end the context")
	}
}
