package acpx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"amai-agent/internal/execution"
)

// Steer hands the message to ACPX, whose process for the session passes it to the agent.
func (l *Layer) Steer(ctx context.Context, s execution.Session, text string, images []execution.Image) error {
	args, env, err := l.prepare(s, true)
	if err != nil {
		return err
	}
	cmd := l.command(ctx, l.acpxHome(s.Backend, true), env, append(args, "steer", "-s", s.Name))
	cmd.Stdin = strings.NewReader(blocks(text, images, nil))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	var reply struct {
		Steered bool      `json:"steered"`
		Error   *rpcError `json:"error"`
	}
	for line := range bytes.Lines(out) {
		_ = json.Unmarshal(line, &reply)
	}
	switch {
	case reply.Steered:
		return nil
	case reply.Error == nil:
		return fmt.Errorf("acpx steer: %w: %s", errors.Join(err, errors.New("unexpected output")), tail(stderr.Bytes(), 500))
	case reply.Error.Data.DetailCode == "ACP_TURN_NOT_ACTIVE":
		return execution.ErrNoTurn
	case reply.Error.Data.DetailCode == "ACP_STEERING_UNSUPPORTED":
		return fmt.Errorf("%s: %w", s.Backend, errors.ErrUnsupported)
	}
	return reply.Error.asError(s.Backend)
}
