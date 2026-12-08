package agent_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lfs/agent"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestAgentErrorsNilSafetyRedactionAndProgramRefusal(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-agent-package",
		"REQ-lfs-transfer-agent-permission",
		"REQ-lfs-transfer-redaction",
		"REQ-lfs-transfer-outcomes",
		"REQ-lfs-transfer-error-data",
	)

	var (
		nilOpt *agent.InvalidOptionsError
		nilLim *agent.LimitExceededError
		nilAgt *agent.FailedError
		nilUnk *agent.OutcomeUnknownError
		nilRef *agent.ProgramRefusedError
	)

	if nilOpt.Error() == "" || nilOpt.GoString() != "(*agent.InvalidOptionsError)(nil)" || nilOpt.Is(agent.ErrInvalidOptions) || nilOpt.Unwrap() != nil {
		t.Fatalf("nil InvalidOptionsError failed nil safety: %q", nilOpt.GoString())
	}
	if nilLim.Error() == "" || nilLim.GoString() != "(*agent.LimitExceededError)(nil)" || nilLim.Is(agent.ErrLimitExceeded) || nilLim.Unwrap() != nil {
		t.Fatalf("nil LimitExceededError failed nil safety: %q", nilLim.GoString())
	}
	if nilAgt.Error() == "" || nilAgt.GoString() != "(*agent.FailedError)(nil)" || nilAgt.Is(agent.ErrAgentFailed) || nilAgt.Unwrap() != nil {
		t.Fatalf("nil FailedError failed nil safety: %q", nilAgt.GoString())
	}
	if nilUnk.Error() == "" || nilUnk.GoString() != "(*agent.OutcomeUnknownError)(nil)" || nilUnk.Is(agent.ErrOutcomeUnknown) || nilUnk.Unwrap() != nil {
		t.Fatalf("nil OutcomeUnknownError failed nil safety: %q", nilUnk.GoString())
	}
	if nilRef.Error() == "" || nilRef.GoString() != "(*agent.ProgramRefusedError)(nil)" || nilRef.Is(agent.ErrProgramRefused) || nilRef.Unwrap() != nil || nilRef.IsProgramRefusal() {
		t.Fatalf("nil ProgramRefusedError failed nil safety: %q", nilRef.GoString())
	}

	secret := "agent-secret-token-777"
	af := &agent.FailedError{
		Op:          "upload",
		Phase:       "complete",
		Agent:       "my-s3",
		OID:         strings.Repeat("a", 64),
		Size:        128,
		Code:        0,
		HasCode:     true,
		ExitCode:    2,
		HasExitCode: true,
		Message:     "PUT https://user:" + secret + "%zz@s3.example.com/obj?sig=" + secret + " Authorization: Bearer " + secret,
	}
	out := af.Error() + " | " + fmt.Sprintf("%#v", af)
	if strings.Contains(out, secret) {
		t.Fatalf("secret leaked in FailedError (including malformed URL): %s", out)
	}
	if !strings.Contains(out, "code=0") || !strings.Contains(out, "exit=2") {
		t.Fatalf("expected HasCode/HasExitCode metadata in %s", out)
	}
	if !errors.Is(af, agent.ErrAgentFailed) {
		t.Fatalf("expected ErrAgentFailed")
	}

	ref := &agent.ProgramRefusedError{Agent: "custom", Program: "/opt/git-lfs-custom", Reason: "denied"}
	if !errors.Is(ref, agent.ErrProgramRefused) || !ref.IsProgramRefusal() {
		t.Fatalf("ProgramRefusedError matching failed")
	}
	if !agent.ErrProgramRefused.IsProgramRefusal() || agent.ErrAgentFailed.IsProgramRefusal() {
		t.Fatalf("agent.ErrorKind.IsProgramRefusal() mismatch")
	}
	if nilOpt.Kind() != "" || nilLim.Kind() != "" || nilAgt.Kind() != "" || nilUnk.Kind() != "" || nilRef.Kind() != "" {
		t.Fatalf("expected empty Kind() on typed-nil agent errors")
	}
	if (&agent.InvalidOptionsError{}).Kind() != agent.ErrInvalidOptions ||
		(&agent.LimitExceededError{}).Kind() != agent.ErrLimitExceeded ||
		af.Kind() != agent.ErrAgentFailed ||
		(&agent.OutcomeUnknownError{}).Kind() != agent.ErrOutcomeUnknown ||
		ref.Kind() != agent.ErrProgramRefused {
		t.Fatalf("non-nil agent error Kind() mismatch")
	}
}
