package envconfig

import (
	"fmt"
	"strings"
)

// VarPipelineFrom selects who authors `.kiln.yaml` for a run (ADR 0005):
// "operator" (the default, also when unset) is the box's checkout;
// "commit" is the commit being built, for runs that are not from a fork.
// It is an environment setting, per box, and never a pipeline field: a
// pipeline that could switch on its own authority would decide it.
const VarPipelineFrom = "KILN_PIPELINE_FROM"

const (
	pipelineFromOperator = "operator"
	pipelineFromCommit   = "commit"
)

// PipelineFromCommit reports that this box opted in to commit-authored
// pipelines.
func (e Env) PipelineFromCommit() bool {
	return e.PipelineFrom == pipelineFromCommit
}

func (e Env) validatePipelineFrom() error {
	switch e.PipelineFrom {
	case "", pipelineFromOperator, pipelineFromCommit:
		return nil
	default:
		return fmt.Errorf("%s=%q: want %q (the default) or %q", VarPipelineFrom, e.PipelineFrom,
			pipelineFromOperator, pipelineFromCommit)
	}
}

func loadPipelineFrom(raw string) string { return strings.TrimSpace(raw) }
