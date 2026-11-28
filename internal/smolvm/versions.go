package smolvm

import (
	"fmt"
	"regexp"
	"strconv"
)

// WindowsVersion is the smolvm release adf installs on Windows: the newest one whose
// stop, restart and branch work there (see KnownIssue).
const WindowsVersion = "1.35.4"

var versionRE = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// KnownIssue describes a problem adf knows the given smolvm version has on goos, or
// returns "". version may be raw `smolvm --version` output.
func KnownIssue(version, goos string) string {
	m := versionRE.FindStringSubmatch(version)
	if m == nil || goos != "windows" {
		return ""
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	patch, _ := strconv.Atoi(m[3])
	if major == 1 && minor == 37 && patch <= 7 {
		return fmt.Sprintf("smolvm %s.%s.%s on Windows cannot stop machines cleanly or restart them (os error 1920, smolvm issue #2473); adf works around it by force-stopping, which can lose a desktop's unsaved state. Install smolvm %s instead",
			m[1], m[2], m[3], WindowsVersion)
	}
	return ""
}
