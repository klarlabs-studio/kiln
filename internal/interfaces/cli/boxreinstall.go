package cli

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// installFlags are the install flags the operator named on the command line.
type installFlags struct {
	every        *time.Duration
	branchesOnly *bool
}

// installManaged are the variables install works out itself each time:
// the interval's tick, the kube pin and the path.
var installManaged = map[string]bool{
	"PATH": true, "KILN_TICK_EVERY": true, "KUBECONFIG": true, execx.KubeconfigOptIn: true,
}

// installedHere says whether this box already has a unit to replace.
func (a *agent) installedHere() (bool, error) {
	path := a.unit
	if a.goos == "linux" {
		path = a.servicePath()
	}
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	}
	return false, err
}

// keepInstalled starts a reinstall from the unit it replaces (#381): what
// the unit sets is kept, and the installing shell or a flag replaces a value
// only when it sets one. It returns a note for every value it keeps that the
// shell would have changed, every value it replaces, and every one it does
// not carry over, by name; values are never printed but for the program,
// the interval, PATH and a dropped KUBECONFIG, which are not secrets.
func (a *agent) keepInstalled(in installedUnit, set installFlags) ([]string, error) {
	var notes []string
	if in.exe != "" && filepath.Base(in.exe) != "kiln" {
		// A wrapper that sets up the box's environment before it runs kiln.
		notes = append(notes, fmt.Sprintf("the unit runs %s, not kiln itself: kept", in.exe))
		a.exe = in.exe
	}

	if set.every != nil {
		if *set.every != in.every {
			notes = append(notes, fmt.Sprintf("--every %s replaces the installed %s", *set.every, in.every))
		}
		a.every = *set.every
	} else if in.every > 0 {
		a.every = in.every
	}
	a.env["KILN_TICK_EVERY"] = a.every.String()

	installedBranches := in.command == "poll"
	if set.branchesOnly != nil {
		if *set.branchesOnly != installedBranches {
			notes = append(notes, fmt.Sprintf("--branches-only=%t replaces the installed %t", *set.branchesOnly, installedBranches))
		}
		a.branchesOnly = *set.branchesOnly
	} else {
		a.branchesOnly = installedBranches
	}

	if in.path != "" {
		if shell := a.path(); shell != in.path {
			notes = append(notes, fmt.Sprintf("PATH is the unit's %s, not this shell's %s", in.path, shell))
		}
		a.unitPath = in.path
	}

	for _, k := range slices.Sorted(maps.Keys(in.env)) {
		v := in.env[k]
		if installManaged[k] {
			continue
		}
		if cur, ok := a.env[k]; ok {
			if cur != v {
				notes = append(notes, fmt.Sprintf("%s: this shell's value replaces the unit's", k))
			}
			continue
		}
		if !slices.Contains(carried, k) {
			notes = append(notes, fmt.Sprintf("%s is kept from the unit: kiln box install does not set it", k))
		}
		a.env[k] = v
	}

	if a.env[execx.KubeconfigOptIn] == "" {
		if f := in.env[execx.KubeconfigOptIn]; f != "" {
			a.env[execx.KubeconfigOptIn], a.env["KUBECONFIG"] = f, f
		} else if kc := in.env["KUBECONFIG"]; kc != "" && kc != os.DevNull {
			notes = append(notes, fmt.Sprintf("KUBECONFIG=%s in the unit is not an opt-in (%s): its runs get %s "+
				"(ADR 0013). Keep a cluster file with kiln box install --kubeconfig FILE, a dedicated, "+
				"least-privilege file; one under ~/.kube, or a copy of ~/.kube/config, is refused, since your "+
				"own clusters are there", kc, execx.KubeconfigOptIn, os.DevNull))
		}
	}

	for k, v := range a.env {
		if err := printable(k, v); err != nil {
			return notes, err
		}
	}
	if err := printable("PATH", a.path()); err != nil {
		return notes, err
	}
	return notes, envconfig.ValidateGitGuardDir(a.env["KILN_GITGUARD_DIR"])
}

// startFromInstalled reads the unit a plain install replaces, if there is
// one, and starts the new one from it, printing each note. A unit it cannot
// read refuses the install rather than lose what is in it.
func (a *agent) startFromInstalled(io IO, fs *flag.FlagSet) error {
	here, err := a.installedHere()
	if err != nil {
		return wrapExit(ExitConfig, err)
	}
	if !here {
		return nil
	}
	in, err := readInstalledUnit(a)
	if err != nil {
		return failWith(ExitConfig, "kiln box install cannot read the unit it would replace, so it would lose "+
			"what is in it: %v. Copy the settings you need, run kiln box uninstall, and install again", err)
	}
	var set installFlags
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "every":
			d := a.every
			set.every = &d
		case "branches-only":
			b := a.branchesOnly
			set.branchesOnly = &b
		}
	})
	notes, err := a.keepInstalled(in, set)
	for _, n := range notes {
		io.print("  note  " + n + "\n")
	}
	if err != nil {
		return wrapExit(ExitConfig, err)
	}
	return nil
}
