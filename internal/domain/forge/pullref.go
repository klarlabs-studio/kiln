package forge

import (
	"strconv"
	"strings"
)

// PullFromRef reads N out of refs/pull/N/head, the ref GitHub keeps for every
// pull request's head. It returns 0 for any other ref: without a number
// nothing can ask the forge whether the head is a fork.
func PullFromRef(ref string) int {
	rest, ok := strings.CutPrefix(ref, "refs/pull/")
	if !ok {
		return 0
	}
	num, ok := strings.CutSuffix(rest, "/head")
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(num)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}
