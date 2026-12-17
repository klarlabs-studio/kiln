package envconfig

import (
	"fmt"
	"strings"
)

// VarPipelineFrom selects who authors `.kiln.yaml` for a run (ADR 0005,
// ADR 0009). Unset: a trusted push to the watched ref follows its own
// commit's file, every other run the box's checkout's. "operator": every
// run follows the checkout's. "commit": every run not from a fork follows
// its commit's.
// It is an environment setting, per box, and never a pipeline field: a
// pipeline that could switch on its own authority would decide it.
const VarPipelineFrom = "KILN_PIPELINE_FROM"

const (
	pipelineFromOperator = "operator"
	pipelineFromCommit   = "commit"
)

// PipelineFromCommit reports that this box opted in to commit-authored
// pipelines for every run not from a fork.
func (e Env) PipelineFromCommit() bool {
	return e.PipelineFrom == pipelineFromCommit
}

// PipelineFromOperator reports that this box pins every run to its
// checkout's pipeline, the watched ref's pushes included.
func (e Env) PipelineFromOperator() bool {
	return e.PipelineFrom == pipelineFromOperator
}

func (e Env) validatePipelineFrom() error {
	switch e.PipelineFrom {
	case "", pipelineFromOperator, pipelineFromCommit:
		return nil
	default:
		return fmt.Errorf("%s=%q: want unset (the default), %q or %q", VarPipelineFrom, e.PipelineFrom,
			pipelineFromOperator, pipelineFromCommit)
	}
}

func loadPipelineFrom(raw string) string { return strings.TrimSpace(raw) }
