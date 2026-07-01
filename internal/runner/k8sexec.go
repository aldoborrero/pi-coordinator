package runner

import (
	"context"
	"fmt"
	"strings"

	openshellv1 "github.com/kagent-dev/kagent/go/api/openshell/gen/openshellv1"
)

// execResult captures a one-shot sandbox command's output and exit code.
type execResult struct {
	exitCode int32
	stdout   string
	stderr   string
}

// execOnce runs a single command in the sandbox via the one-shot ExecSandbox RPC
// and collects stdout/stderr/exit. Returns a non-nil error when the command exits
// non-zero (with the captured streams on the result for context).
func (a *agentharnessProvisioner) execOnce(ctx context.Context, sbID, workdir string, argv []string, stdin []byte) (execResult, error) {
	cli, err := a.dialOpenShell(ctx)
	if err != nil {
		return execResult{}, err
	}
	stream, err := cli.ExecSandbox(ctx, &openshellv1.ExecSandboxRequest{
		SandboxId: sbID,
		Command:   argv,
		Stdin:     stdin,
		Workdir:   workdir,
	})
	if err != nil {
		return execResult{}, err
	}
	var out, errb strings.Builder
	code := int32(-1)
	for {
		ev, recvErr := stream.Recv()
		if recvErr != nil {
			break // includes io.EOF at end of stream
		}
		switch p := ev.GetPayload().(type) {
		case *openshellv1.ExecSandboxEvent_Stdout:
			out.Write(p.Stdout.GetData())
		case *openshellv1.ExecSandboxEvent_Stderr:
			errb.Write(p.Stderr.GetData())
		case *openshellv1.ExecSandboxEvent_Exit:
			code = p.Exit.GetExitCode()
		}
	}
	if code != 0 {
		return execResult{code, out.String(), errb.String()},
			fmt.Errorf("exec %q exit %d: %s", argv, code, strings.TrimSpace(errb.String()))
	}
	return execResult{code, out.String(), errb.String()}, nil
}
