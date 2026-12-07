package api

import "fmt"

// DegenerateOutputError reports that the model fell into a repetition loop and
// the client stopped reading the response. It is a terminal condition: retrying
// the same prompt with the same model tends to reproduce the loop, so the engine
// must not route it through the normal retry/fallback path.
type DegenerateOutputError struct {
	// Reason is "lines" or "words" from pkg/degeneration.
	Reason string
	// Runes is how many decoded runes had been seen when the detector fired.
	Runes int
}

func (e *DegenerateOutputError) Error() string {
	if e == nil {
		return "degenerate model output"
	}
	return fmt.Sprintf("degenerate model output: repeated %s after %d characters; generation stopped",
		e.Reason, e.Runes)
}
