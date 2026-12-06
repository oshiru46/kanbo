package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// `kanbo sign` is the program git starts to sign a commit that Kanbo makes (git's gpg.ssh.program, called
// the way git calls ssh-keygen: -Y sign -n git -f KEYFILE [-U] FILE, the signature expected in FILE.sig).
// It holds no key. It takes the commit to the running Kanbo together with the ticket Kanbo gave the git
// command (KANBO_SIGN_TICKET), and Kanbo's vault signs, once per ticket. Started by anyone else it has no
// ticket and signs nothing.

// signArgs says whether the program was started to sign, and with what arguments. git starts its
// gpg.ssh.program with ssh-keygen's arguments and nothing before them (-Y sign ...), so that is how the
// program is recognised; `kanbo sign -Y sign ...` is the same thing by name.
func signArgs(args []string) ([]string, bool) {
	switch {
	case len(args) > 0 && args[0] == "sign":
		return args[1:], true
	case len(args) > 0 && args[0] == "-Y":
		return args, true
	}
	return nil, false
}

// signMain is `kanbo sign`; it returns the exit code.
func signMain(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	action, namespace, file := "", "", ""
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-Y" || a == "-n" || a == "-f" || a == "-O" || a == "-I" || a == "-s":
			if i++; i < len(args) {
				switch a {
				case "-Y":
					action = args[i]
				case "-n":
					namespace = args[i]
				}
			}
		case strings.HasPrefix(a, "-"):
			// -U (the key is with an agent) and whatever else: nothing to do with it here.
		default:
			file = a
		}
	}
	fail := func(msg string) int {
		fmt.Fprintln(stderr, "kanbo sign: "+msg)
		return 1
	}
	if action != "sign" {
		// Checking a signature needs no key. Should git ever ask this program to, ssh-keygen does it.
		bin, err := exec.LookPath("ssh-keygen")
		if err != nil {
			return fail("署名のほかは ssh-keygen に任せますが、ssh-keygen が見つかりません")
		}
		cmd := exec.Command(bin, args...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
		if err := cmd.Run(); err != nil {
			if exit, ok := err.(*exec.ExitError); ok {
				return exit.ExitCode()
			}
			return fail(err.Error())
		}
		return 0
	}
	ticket := os.Getenv("KANBO_SIGN_TICKET")
	if ticket == "" || file == "" {
		return fail("Kanbo が自分のコミットに署名するときにだけ使えます（git から、Kanbo の出したチケットつきで呼ばれます）")
	}
	base := os.Getenv("KANBO_URL")
	if base == "" {
		base = "http://127.0.0.1:8787"
	}
	message, err := os.ReadFile(file)
	if err != nil {
		return fail(err.Error())
	}
	body, _ := json.Marshal(map[string]string{"ticket": ticket, "namespace": namespace, "message": base64.StdEncoding.EncodeToString(message)})
	var out struct{ Signature string }
	if err := artifactCall("POST", strings.TrimRight(base, "/")+"/api/vault/sign", body, &out); err != nil {
		return fail(err.Error())
	}
	if !strings.HasPrefix(out.Signature, "-----BEGIN SSH SIGNATURE-----") {
		return fail("Kanbo から署名が返りませんでした")
	}
	if err := os.WriteFile(file+".sig", []byte(out.Signature), 0o600); err != nil {
		return fail(err.Error())
	}
	return 0
}
