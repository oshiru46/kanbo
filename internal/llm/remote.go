package llm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"
)

// Stopping what runs in a WSL distribution or on an SSH host. Cancelling the command here ends only the
// local wsl.exe or ssh: what it started over there has no terminal that would tell it, and can go on
// working (an agent editing files, a test run) while Kanbo already commits and cleans up. So a command
// started there first writes its process id to a file, and stopping it means going there once more and
// ending that process with everything below it.

// Guarded is the bash script that runs "$@" with its own process id noted in the file named by $0, which
// is removed when it ends. Use: bash -lc Guarded <pidfile> program arguments...
const Guarded = `trap 'rm -f "$0"' EXIT; echo $$ > "$0"; "$@"`

// GuardedLine is Guarded for one command line, given as $1, instead of a program and its arguments.
const GuardedLine = `trap 'rm -f "$0"' EXIT; echo $$ > "$0"; eval "$1"`

// NewPidFile names a file, in the place's temporary folder, for a guarded command's process id.
func NewPidFile() string {
	raw := make([]byte, 8)
	rand.Read(raw)
	return "/tmp/kanbo-" + hex.EncodeToString(raw) + ".pid"
}

// stopScript ends the process noted in $1 and all its descendants: asked first, then forced.
const stopScript = `p=$(cat "$1" 2>/dev/null); rm -f "$1"; [ -n "$p" ] || exit 0
tree() { for c in $(pgrep -P "$1" 2>/dev/null); do tree "$c"; done; echo "$1"; }
all=$(tree "$p"); kill -TERM $all 2>/dev/null; sleep 2; kill -KILL $all 2>/dev/null; exit 0`

// StopRemote ends the guarded command whose process id is in pidFile at the place (a WSL distribution or
// an SSH target), with everything it started. A command that has already ended left no file: nothing happens.
func StopRemote(place, pidFile string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	wslCommand(ctx, place, "", "sh", "-c", stopScript, "sh", pidFile).Run()
}
