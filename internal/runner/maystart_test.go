package runner

import (
	"context"
	"errors"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

// A command whose unit is gone before it started, and whose files the disk cannot take back: it could still start, so nobody says that
// it has ended. Whoever follows it hears why, and once the disk takes it, that it never started. A directory in the way of the
// rename stands for the disk.
func TestCannotWithdraw(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeSystemd{gone: func(string) (bool, error) { return true, nil }}
		r, c := newRunner(t, f)
		r.poll, r.unitPoll = time.Second, time.Second
		if err := r.makeFiles(c); err != nil {
			t.Fatal(err)
		}
		base := r.base(c.Run, c.N)
		if err := os.Mkdir(base+".stopped", 0700); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		if _, err := r.Attach(ctx, c, 0, func(Line) {}); !errors.Is(err, ErrMayStart) || !waiting(base) || ctx.Err() != nil {
			t.Errorf("err = %v, waiting %v", err, waiting(base))
		}
		if err := r.Stop(ctx, c.Run, c.N); err == nil {
			t.Error("it is said to be stopped, and could still start")
		}
		if err := os.Remove(base + ".stopped"); err != nil {
			t.Fatal(err)
		}
		if e, err := r.Attach(ctx, c, 0, func(Line) {}); err != nil || !e.NeverStarted || waiting(base) {
			t.Errorf("once the disk takes it: %+v, %v", e, err)
		}
	})
}
