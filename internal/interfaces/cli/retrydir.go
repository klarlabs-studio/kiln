package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"

	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/retryreq"
)

// consumedRetries is where a box records the retry requests it acted on,
// beside its ledger.
const consumedRetries = "retry-consumed.json"

// loginAccount says whether uid is a person's account rather than a system
// one: a box running as one runs as the operator (ADR 0015). macOS starts
// login accounts at 500, Linux at 1000.
func loginAccount(uid int, goos string) bool {
	if goos == "darwin" {
		return uid >= 500
	}
	return uid >= 1000
}

// defaultRetryDir is the retry directory of a box that runs as the
// operator: in the operator's own configuration.
func defaultRetryDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "kiln", "retry"), nil
}

// boxRetries is where this box reads the operator's retry requests (ADR
// 0018), or nil for none. The unit names the directory and its owner for a
// box on its own user. Without them, a box running as the operator reads
// the operator's default directory; a box user's box installed before kiln
// retry reads none, since its own runs could write a default directory.
func boxRetries(env envconfig.Env, stateDir string, log func(string, ...any)) (*retryreq.Dir, error) {
	consumed := filepath.Join(stateDir, consumedRetries)
	if env.RetryDir != "" {
		uid, err := strconv.Atoi(env.RetryUID)
		if err != nil || uid < 0 {
			return nil, fmt.Errorf("KILN_RETRY_DIR is set but KILN_RETRY_UID %q is not a uid", env.RetryUID)
		}
		return &retryreq.Dir{Path: env.RetryDir, UID: uid, Consumed: consumed, Log: log}, nil
	}
	if !loginAccount(os.Getuid(), runtime.GOOS) {
		return nil, nil
	}
	dir, err := defaultRetryDir()
	if err != nil {
		return nil, err
	}
	return &retryreq.Dir{Path: dir, UID: os.Getuid(), Consumed: consumed, Log: log}, nil
}
