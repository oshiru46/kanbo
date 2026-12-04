package browse

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Main is `kanbo browse`: it reads a script (a file, or - for stdin), runs it and returns the exit code.
// When a step fails, it says which, and saves a picture of the page as browse-failed.png.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("browse", flag.ContinueOnError)
	fs.SetOutput(stderr)
	program := fs.String("browser", "", "headless Chrome or Edge to drive")
	out := fs.String("out", ".", "folder for the pictures")
	total := fs.Duration("timeout", 2*time.Minute, "time limit for the whole script")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *program == "" || fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: kanbo browse -browser PROGRAM [-out DIR] [-timeout 2m] SCRIPT.json|-")
		return 2
	}
	var data []byte
	var err error
	if fs.Arg(0) == "-" {
		data, err = io.ReadAll(stdin)
	} else {
		data, err = os.ReadFile(fs.Arg(0))
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	script, err := Parse(data)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), *total)
	defer cancel()
	if err := os.MkdirAll(*out, 0o755); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	profile, err := os.MkdirTemp(*out, "browse-profile-")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	w, h := script.Width, script.Height
	if w == 0 {
		w = 1280
	}
	if h == 0 {
		h = 900
	}
	b, err := Launch(ctx, *program, filepath.Clean(profile), w, h)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer b.Close()
	r := &Runner{B: b, Out: stdout, OutDir: *out}
	if err := r.Run(ctx, script.Steps); err != nil {
		fmt.Fprintln(stderr, "失敗:", err)
		sctx, c2 := context.WithTimeout(context.Background(), 10*time.Second)
		defer c2()
		if p, e := r.Shot(sctx, "browse-failed"); e == nil {
			fmt.Fprintln(stderr, "そのときの画面:", p)
		}
		return 1
	}
	return 0
}
