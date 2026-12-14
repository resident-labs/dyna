package harness

import (
	"context"

	"github.com/resident-labs/dyna/contract"
)

// ReadFiles fetches a bounded batch of prompt files from the turn's compute
// placement. Missing files are omitted. A lost placement is an error, never a
// request to try the same paths on the machine running the model.
type ReadFiles func(context.Context, contract.TurnID, []string) (map[string][]byte, error)
