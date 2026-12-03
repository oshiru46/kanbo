package main

import "runtime/debug"

// version is the release this executable was built as. The release workflow sets it with -ldflags; a build
// made by hand is "dev".
var version = "dev"

// buildVersion is what Kanbo calls itself: the release, and the commit it was built from when Go recorded
// one, marked with "+" when the source had uncommitted changes.
func buildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return version
	}
	rev, dirty := "", false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return version
	}
	if len(rev) > 7 {
		rev = rev[:7]
	}
	if dirty {
		rev += "+"
	}
	return version + " (" + rev + ")"
}
