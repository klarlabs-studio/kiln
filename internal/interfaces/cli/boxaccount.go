package cli

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// boxAccount is what the user database says of a box user: what the install
// script checks before it runs a box as that user (#287).
type boxAccount struct {
	Shell string
	Home  string
	// HomeUID owns Home; -1 when it is not there.
	HomeUID int
	// Admin names a group that makes the account an administrator, or
	// root-equivalent (admin, wheel; sudo, docker, lxd, disk on Linux); "".
	Admin string
}

// adminGroups are the groups that make a member an administrator, or as
// good as root: the ones the install script refuses a box user in.
var adminGroups = map[string][]string{
	"darwin": {"admin", "wheel"},
	"linux":  {"sudo", "wheel", "admin", "docker", "lxd", "disk"},
}

// noLoginShells are the shells of an account nobody logs in to.
var noLoginShells = []string{"/usr/bin/false", "/bin/false", "/usr/sbin/nologin", "/sbin/nologin"}

// lookupBoxAccount reads name's account from this machine's user database,
// with the same tools the install script uses.
func lookupBoxAccount(goos string) func(name string) (boxAccount, error) {
	return func(name string) (boxAccount, error) {
		if !boxUserName.MatchString(name) {
			return boxAccount{}, fmt.Errorf("%q is not a user name kiln looks up", name)
		}
		var a boxAccount
		if goos == "darwin" {
			for _, kv := range []struct {
				key string
				to  *string
			}{{"UserShell", &a.Shell}, {"NFSHomeDirectory", &a.Home}} {
				out, err := exec.Command("/usr/bin/dscl", ".", "-read", "/Users/"+name, kv.key).Output() //nolint:gosec // a name boxUserName accepted
				if err != nil {
					return boxAccount{}, fmt.Errorf("dscl: %w", err)
				}
				*kv.to = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(out)), kv.key+":"))
			}
			a.HomeUID = homeOwner(a.Home)
			for _, g := range adminGroups[goos] {
				if exec.Command("/usr/sbin/dseditgroup", "-o", "checkmember", "-m", name, g).Run() == nil { //nolint:gosec // as above
					a.Admin = g
					break
				}
			}
			return a, nil
		}
		out, err := exec.Command("/usr/bin/getent", "passwd", name).Output() //nolint:gosec // as above
		if err != nil {
			return boxAccount{}, fmt.Errorf("getent: %w", err)
		}
		f := strings.Split(strings.TrimSpace(string(out)), ":")
		if len(f) < 7 {
			return boxAccount{}, errors.New("getent: a malformed entry")
		}
		a.Home, a.Shell = f[5], f[6]
		a.HomeUID = homeOwner(a.Home)
		groups, err := exec.Command("/usr/bin/id", "-nG", name).Output() //nolint:gosec // as above
		if err != nil {
			return boxAccount{}, fmt.Errorf("id: %w", err)
		}
		for _, g := range strings.Fields(string(groups)) {
			for _, admin := range adminGroups[goos] {
				if g == admin && a.Admin == "" {
					a.Admin = g
				}
			}
		}
		return a, nil
	}
}

// homeOwner is the uid that owns home, or -1.
func homeOwner(home string) int {
	if home == "" {
		return -1
	}
	uid, err := ownerUID(home)
	if err != nil {
		return -1
	}
	return uid
}

// notDedicated says why the account of uid is not a box user of its own, or
// "": what the install script refuses (an administrator, a login shell, a
// home that is not its own) and a user that runs another service (#287).
func notDedicated(a boxAccount, uid int, services []string) string {
	switch {
	case a.Admin != "":
		return "it is in the group " + a.Admin + ", an administrator's"
	case !containsString(noLoginShells, a.Shell):
		return "its shell is " + a.Shell + ", one you can log in with"
	case a.HomeUID != uid:
		return fmt.Sprintf("its home %s is not its own (owner uid %d)", a.Home, a.HomeUID)
	case len(services) > 0:
		return "it also runs " + strings.Join(services, ", ")
	}
	return ""
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// otherServices are the units in dirs, other than kiln's boxes, that run as
// user: a box user that runs another service shares a uid with it.
func otherServices(dirs []string, user string) []string {
	var found []string
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			n := e.Name()
			if strings.HasPrefix(n, boxLabelPrefix) || (!strings.HasSuffix(n, ".plist") && !strings.HasSuffix(n, ".service")) {
				continue
			}
			if runAs, err := unitUser(filepath.Join(dir, n)); err == nil && runAs == user {
				found = append(found, strings.TrimSuffix(strings.TrimSuffix(n, ".plist"), ".service"))
			}
		}
	}
	return found
}

// unitUserIn reads the user a unit's raw content names; "" for root.
func unitUserIn(unit string, raw []byte) string {
	if strings.HasSuffix(unit, ".plist") {
		if m := plistUserName.FindSubmatch(raw); m != nil {
			return html.UnescapeString(strings.TrimSpace(string(m[1])))
		}
		return ""
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		if v, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "User="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
