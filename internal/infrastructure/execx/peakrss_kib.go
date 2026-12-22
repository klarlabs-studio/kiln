//go:build unix && !darwin

package execx

// maxrssUnit: Linux and the BSDs report ru_maxrss in kibibytes.
const maxrssUnit = 1024
