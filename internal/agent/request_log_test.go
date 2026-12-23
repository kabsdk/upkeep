package agent

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/link"
)

// Whom the Upkeep server names in a request is no line of its own in the agent's log.
func TestRequestLogIsOneLine(t *testing.T) {
	var b bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	requests := make(chan *link.Request, 1)
	requests <- &link.Request{Seq: 1, Job: "patch", By: "kabs\nanother line"}
	answer(ctx, &fakeJobs{answers: map[uint64]jobs.Answer{}}, requests, func(link.Msg) bool { cancel(); return true },
		slog.New(slog.NewTextHandler(&b, nil)))
	message, _, _ := strings.Cut(b.String(), " request=")
	if strings.Contains(message, `\n`) {
		t.Errorf("two lines: %s", message)
	}
}
