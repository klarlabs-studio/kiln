package retryreq

import "testing"

// The rules, on stat values a test cannot make real without root: another
// owner, root's sticky directories.
func TestTheTrustRules(t *testing.T) {
	const op = 501
	for name, c := range map[string]struct {
		err  error
		want bool // trusted
	}{
		"dir: the operator's, 0755":       {judgeDir(true, op, 0o755, op), true},
		"dir: another uid's":              {judgeDir(true, 502, 0o755, op), false},
		"dir: root's":                     {judgeDir(true, 0, 0o755, op), false},
		"dir: not a directory":            {judgeDir(false, op, 0o755, op), false},
		"dir: world-writable":             {judgeDir(true, op, 0o757, op), false},
		"ancestor: root's 0755":           {judgeAncestor(0, 0o755, op), true},
		"ancestor: the operator's":        {judgeAncestor(op, 0o700, op), true},
		"ancestor: root's sticky 1777":    {judgeAncestor(0, 0o1777, op), true},
		"ancestor: another uid's":         {judgeAncestor(502, 0o755, op), false},
		"ancestor: the operator's 1777":   {judgeAncestor(op, 0o1777, op), false},
		"ancestor: root's 0777, unsticky": {judgeAncestor(0, 0o777, op), false},
		"file: the operator's, 0644":      {judgeFile(true, 1, op, 0o644, 100, op), true},
		"file: another uid's":             {judgeFile(true, 1, 502, 0o644, 100, op), false},
		"file: root's":                    {judgeFile(true, 1, 0, 0o644, 100, op), false},
		"file: two links":                 {judgeFile(true, 2, op, 0o644, 100, op), false},
		"file: not regular":               {judgeFile(false, 1, op, 0o644, 100, op), false},
		"file: group-writable":            {judgeFile(true, 1, op, 0o664, 100, op), false},
		"file: too large":                 {judgeFile(true, 1, op, 0o644, MaxSize+1, op), false},
		"file: exactly the limit":         {judgeFile(true, 1, op, 0o644, MaxSize, op), true},
	} {
		if trusted := c.err == nil; trusted != c.want {
			t.Errorf("%s: trusted %v (%v), want %v", name, trusted, c.err, c.want)
		}
	}
}
