package aix

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// ParseWhoBoot returns the boot time from `who -b` output, e.g.
//
//	.        system boot  Nov 03 10:21
//
// The command must run in the C locale with TZ=UTC0. AIX prints no year; it is
// taken from now, moving back one year if that would put the boot in the future.
func ParseWhoBoot(out []byte, now time.Time) (time.Time, error) {
	const marker = "system boot"
	for _, line := range strings.Split(string(out), "\n") {
		i := strings.Index(line, marker)
		if i < 0 {
			continue
		}
		ts := strings.Join(strings.Fields(line[i+len(marker):]), " ")
		t, err := time.Parse("Jan 2 15:04", ts)
		if err != nil {
			return time.Time{}, fmt.Errorf("unrecognised boot time %q: %w", ts, err)
		}
		now = now.UTC()
		t = time.Date(now.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, time.UTC)
		if t.After(now.Add(24 * time.Hour)) {
			t = t.AddDate(-1, 0, 0)
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("no system boot record in who -b output %q", strings.TrimSpace(string(out)))
}

// BootID returns a stable identifier for the current boot. AIX has no
// equivalent of Linux's /proc/sys/kernel/random/boot_id, so the ID is derived
// from the boot record in /etc/utmp as reported by `who -b`.
//
// It must equal the boot ID in the node status: the daemon reports a reboot as
// complete only once the kubelet reports the daemon's own boot ID. So this is
// the same derivation as pkg/kubelet/aixstats in the AIX kubelet, and the tests
// of both check the same example.
func BootID(ctx context.Context, r Runner) (string, error) {
	return bootID(ctx, r, time.Now())
}

func bootID(ctx context.Context, r Runner, now time.Time) (string, error) {
	out, err := r.Run(ctx, CmdEnv, "TZ=UTC0", CmdWho, "-b")
	if err != nil {
		return "", fmt.Errorf("reading boot time: %w", err)
	}
	t, err := ParseWhoBoot(out, now)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte("aix-boot:" + t.Format(time.RFC3339)))
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16]), nil
}

// RebootLog holds the output of the last shutdown command.
const RebootLog = "/var/log/machine-config-daemon-reboot.log"

// RebootScript returns a shell script that runs shutdown -Fr detached, so that
// it survives the daemon it stops, and watches it for wait seconds. If shutdown
// fails in that time, the script prints its output and fails too; output and
// status also go to logFile.
func RebootScript(shutdown, logFile string, wait int) string {
	return fmt.Sprintf(`%[1]s sh -c '%[2]s -Fr; rc=$?; echo "%[2]s -Fr: exit status $rc"; exit $rc' >%[3]s 2>&1 &
pid=$!
i=0
while [ $i -lt %[4]d ]; do
	if ! kill -0 $pid 2>/dev/null; then
		wait $pid && exit 0
		cat %[3]s >&2
		exit 1
	fi
	sleep 1
	i=$((i + 1))
done
`, CmdNohup, shutdown, logFile, wait)
}

// OSLevel is the parsed output of `oslevel -s`, e.g. 7300-02-01-2346.
type OSLevel struct {
	Raw        string
	Version    string // "7.3"
	TL         string // technology level, "02"
	SP         string // service pack, "01"
	BuildDate  string // "2346"
	MajorMinor [2]int
}

var oslevelRE = regexp.MustCompile(`^(\d)(\d)00-(\d{2})-(\d{2})-(\d{4})$`)

// ParseOSLevel parses `oslevel -s` output. oslevel also queries the RPM
// database, and prints that database's errors before the level if it is
// damaged, so lines that are not a level are ignored.
func ParseOSLevel(out []byte) (OSLevel, error) {
	var raw string
	var m []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if match := oslevelRE.FindStringSubmatch(line); match != nil {
			raw, m = line, match
		}
	}
	if m == nil {
		return OSLevel{}, fmt.Errorf("unexpected oslevel -s output %q", strings.TrimSpace(string(out)))
	}
	lvl := OSLevel{Raw: raw, Version: m[1] + "." + m[2], TL: m[3], SP: m[4], BuildDate: m[5]}
	lvl.MajorMinor = [2]int{int(m[1][0] - '0'), int(m[2][0] - '0')}
	return lvl, nil
}

// GetOSLevel runs `oslevel -s`.
func GetOSLevel(ctx context.Context, r Runner) (OSLevel, error) {
	out, err := r.Run(ctx, CmdOslevel, "-s")
	if err != nil {
		return OSLevel{}, err
	}
	return ParseOSLevel(out)
}

// MinimumSupportedOSLevel is the oldest AIX release Go supports.
var MinimumSupportedOSLevel = [2]int{7, 2}

// CheckSupported returns an error for AIX releases older than 7.2.
func (l OSLevel) CheckSupported() error {
	if l.MajorMinor[0] < MinimumSupportedOSLevel[0] ||
		(l.MajorMinor[0] == MinimumSupportedOSLevel[0] && l.MajorMinor[1] < MinimumSupportedOSLevel[1]) {
		return fmt.Errorf("AIX %s is not supported; AIX %d.%d or later is required", l.Version, MinimumSupportedOSLevel[0], MinimumSupportedOSLevel[1])
	}
	return nil
}

const msgLslppNoMatch = "0504-308" // lslpp: No match was found for the SWVPD data search.

// ParseLslppW reports whether `lslpp -w <path>` output lists path as owned by
// a fileset. The data rows are "<path> <fileset> <type>".
func ParseLslppW(out []byte, path string) bool {
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == path {
			return true
		}
	}
	return false
}

// failedSilently reports whether a command exited with status 1 and printed
// nothing. lslpp -w on AIX 7.2 does this for a file that no fileset owns.
func failedSilently(out []byte, err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && len(bytes.TrimSpace(out)) == 0
}

// IsFileOwnedByPackage reports whether path belongs to an installp fileset or,
// when the AIX Toolbox RPM database is present, to an RPM. This decides
// whether the daemon keeps a pristine ".orig" copy before overwriting a file,
// exactly as it does for RPM-owned files on RHEL.
func IsFileOwnedByPackage(ctx context.Context, r Runner, path string, haveRPM bool) (bool, error) {
	out, err := r.Run(ctx, CmdLslpp, "-w", path)
	switch {
	case err == nil && ParseLslppW(out, path):
		return true, nil
	case err != nil && !hasMessageCode(out, msgLslppNoMatch) && !failedSilently(out, err):
		return false, fmt.Errorf("checking fileset ownership of %s: %w", path, err)
	}
	if !haveRPM {
		return false, nil
	}
	if _, err := r.Run(ctx, CmdRpm, "-qf", path); err == nil {
		return true, nil
	}
	return false, nil
}
