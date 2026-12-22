// upkeep-ca is Upkeep's CA, for whoever deploys the machines (decision 15): it makes the CA, checks and signs what a
// machine asks for, and revokes. It runs where the deployment keeps the CA's key, never on the Upkeep server.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/kabsdk/upkeep/internal/ca"
	"github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/version"
)

const usage = `Usage:
  upkeep-ca init DIR --key FILE
      make the CA: a new key in FILE, which only you can read, and DIR/ca.pem and DIR/crl.pem
  upkeep-ca sign DIR MACHINE --key FILE [--server] [--rebuilt] < REQUESTS
      check and sign what MACHINE asks for, as "upkeep-agent certificates --requests" printed it on MACHINE, or
      "upkeep-server certificates --requests" with --server; prints that with the CA and its CRL, for
      "certificates --install" on MACHINE. --rebuilt: MACHINE was revoked and has been rebuilt since. On stderr it says
      what it signed, and how much the CRL revokes
  upkeep-ca revoke DIR MACHINE --key FILE
      revoke every certificate signed for MACHINE, sign DIR/crl.pem again, and sign nothing more for MACHINE until
      it has been rebuilt. Every other machine gets the new CRL with the next sign and certificates --install
  upkeep-ca crl DIR --key FILE
      sign DIR/crl.pem again, with every certificate in DIR/revoked: when sign says that it leaves some out, as after
      a conflict in git
  upkeep-ca version

It exits 0 when it did it, 1 when it refused, and 2 when it was called wrongly or couldn't read stdin.

DIR isn't secret: keep it with the deployment's files, such as in git, and commit all of it after every sign and revoke.
Without it nobody can revoke what was signed. The key is secret, and never goes in DIR.
`

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, time.Now())) }

func run(args []string, stdin io.Reader, stdout, stderr io.Writer, now time.Time) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	fs := flag.NewFlagSet("upkeep-ca "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	key := fs.String("key", "", "the CA's key")
	server := fs.Bool("server", false, "the requests are the Upkeep server's")
	rebuilt := fs.Bool("rebuilt", false, "the machine was revoked, and has been rebuilt since")
	pos, err := parse(fs, args[1:])
	if err != nil {
		return 2
	}
	want := map[string]int{"init": 1, "sign": 2, "revoke": 2, "crl": 1, "version": 0, "help": 0}
	n, ok := want[args[0]]
	switch {
	case !ok:
		fmt.Fprintf(stderr, "upkeep-ca: unknown command %q\n%s", args[0], usage)
		return 2
	case len(pos) != n:
		fmt.Fprintf(stderr, "upkeep-ca %s: give %s\n%s", args[0], map[int]string{0: "nothing more", 1: "DIR",
			2: "DIR and MACHINE"}[n], usage)
		return 2
	case n > 0 && *key == "":
		fmt.Fprintf(stderr, "upkeep-ca %s: --key FILE is missing: the file with the CA's key\n%s", args[0], usage)
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "upkeep-ca %s: %v\n", args[0], err)
		return 1
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(stdout, "upkeep-ca", version.Version)
		return 0
	case "help":
		fmt.Fprint(stdout, usage)
		return 0
	case "init":
		if _, err := os.Lstat(*key); err == nil {
			return fail(fmt.Errorf("%s is there already. A CA's key is made once: to use it, give it to sign and revoke", *key))
		}
		if err := ca.Init(pos[0], *key, now); err != nil {
			return fail(err)
		}
		fmt.Fprintf(stdout, "The CA is in %s, and its key in %s. Keep the key secret, and the directory with the "+
			"deployment's files.\n", pos[0], *key)
		return 0
	}
	c, err := ca.Open(pos[0], *key)
	if err != nil {
		return fail(err)
	}
	const give = "Then give every other machine the new CRL: certificates --requests, sign and certificates --install, as for a " +
		"renewal, and restart its agent."
	switch args[0] {
	case "revoke":
		n, err := c.Revoke(pos[1], now)
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(stdout, "Revoked %s of %s. Commit all of %s. %s\n", certs(n), pos[1], pos[0], give)
		return 0
	case "crl":
		n, err := c.SignCRL(now)
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(stdout, "Signed %s/crl.pem again. It revokes %s that it left out. Commit it. %s\n", pos[0], certs(n), give)
		return 0
	}
	var reqs []ca.Request
	if err := json.NewDecoder(io.LimitReader(stdin, 1<<20)).Decode(&reqs); err != nil {
		fmt.Fprintf(stderr, "upkeep-ca sign: stdin isn't what certificates --requests prints: %v\n", err)
		return 2
	}
	signed, err := c.Sign(pos[1], reqs, *server, *rebuilt, now)
	if err != nil {
		return fail(err)
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(signed); err != nil {
		return fail(err)
	}
	if err := told(stderr, pos[0], pos[1], signed, now); err != nil {
		return fail(err)
	}
	return 0
}

func certs(n int) string {
	if n == 1 {
		return "1 certificate"
	}
	return fmt.Sprintf("%d certificates", n)
}

// told says on stderr what was signed for the machine, and in the CA's last year that it ends.
func told(stderr io.Writer, dir, machine string, signed *ca.Signed, now time.Time) error {
	from, err := signed.Trust(nil)
	if err != nil {
		return err
	}
	what := "Nothing to sign for " + machine
	for i, s := range signed.Certificates {
		c, err := identity.ReadCertificate([]byte(s.Certificate))
		if err != nil {
			return err
		}
		if i == 0 {
			what = "Signed for " + machine
		}
		what += fmt.Sprintf("%s for %s, number %v, good until %s", map[bool]string{true: ":", false: ","}[i == 0], s.Use, c.SerialNumber,
			c.NotAfter.Local().Format(time.DateOnly))
	}
	if len(signed.Certificates) > 0 {
		what += ". Commit all of " + dir
	}
	fmt.Fprintf(stderr, "%s. The CRL that comes with it revokes %s.\n", what, certs(from.Revoked()))
	if from.Until().Before(now.AddDate(1, 0, 0)) {
		fmt.Fprintf(stderr, "The CA itself ends on %s, and no certificate is good for longer. Replace it before its last 60 days, on "+
			"every machine: see \"Replacing the CA\" in Upkeep's documentation.\n", from.Until().Local().Format(time.DateOnly))
	}
	return nil
}

// parse takes the flags wherever they are, and gives the rest in order.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos, args = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
}
