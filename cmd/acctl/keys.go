package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/mondeep31/agent-comp/internal/auth"
)

// defaultKeysFile is where deploy/install.sh puts the API keys.
const defaultKeysFile = "/etc/agent-comp/api-keys" //nolint:gosec // a path, not a credential

const reloadHint = "reload acd to apply: sudo systemctl reload acd"

func keygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	appendTo := fs.String("append", "", "add the key's digest to this keys file")
	out := fs.String("o", "", "write the token to this new file (0600) instead of stdout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: acctl keygen [-append FILE] [-o TOKENFILE] NAME")
	}
	name := fs.Arg(0)
	token, line, err := auth.Generate(name)
	if err != nil {
		return err
	}
	// Claim the token file first, so a name clash fails before the key is
	// added to the keys file.
	var tokenFile *os.File
	if *out != "" {
		tokenFile, err = os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
	}
	if *appendTo == "" {
		fmt.Fprintf(os.Stderr, "add this line to the api keys file, then %s:\n%s\n", reloadHint, line)
	} else if err := auth.AppendKey(*appendTo, line, "created "+time.Now().UTC().Format(time.DateOnly)); err != nil {
		if tokenFile != nil {
			_ = tokenFile.Close()
			_ = os.Remove(*out)
		}
		return err
	}
	if tokenFile == nil {
		fmt.Println(token)
	} else {
		_, err := fmt.Fprintln(tokenFile, token)
		if cerr := tokenFile.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	id := line[len(name)+1:][:auth.IDLen]
	if *appendTo != "" {
		fmt.Fprintf(os.Stderr, "added key %s for %q to %s; %s\n", id, name, *appendTo, reloadHint)
	}
	if *out != "" {
		fmt.Fprintf(os.Stderr, "token written to %s\n", *out)
	}
	return nil
}

func listKeys(args []string) error {
	fs := flag.NewFlagSet("keys", flag.ContinueOnError)
	file := fs.String("file", defaultKeysFile, "keys file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	keys, err := auth.ReadFile(*file)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tID\tCOMMENT")
	for _, k := range keys {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", k.Name, k.ID, k.Comment)
	}
	return tw.Flush()
}

func revoke(args []string) error {
	fs := flag.NewFlagSet("revoke", flag.ContinueOnError)
	file := fs.String("file", defaultKeysFile, "keys file")
	id := fs.String("id", "", "remove the key with this id (see acctl keys)")
	name := fs.String("name", "", "remove every key of this name; needs -all")
	all := fs.Bool("all", false, "confirm removing every key of -name, which stops its sandboxes and deletes its snapshots")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var match func(auth.KeyInfo) bool
	switch {
	case fs.NArg() != 0 || (*id == "") == (*name == ""):
		return errors.New("usage: acctl revoke [-file FILE] -id ID | -name NAME -all")
	case *id != "":
		match = func(k auth.KeyInfo) bool { return k.ID == *id }
	case !*all:
		return fmt.Errorf("revoking every key of %q also stops its sandboxes and deletes its snapshots; add -all to confirm", *name)
	default:
		match = func(k auth.KeyInfo) bool { return k.Name == *name }
	}
	removed, err := auth.RemoveKeys(*file, match)
	if err != nil {
		return err
	}
	if len(removed) == 0 {
		return errors.New("no matching key")
	}
	for _, k := range removed {
		fmt.Fprintf(os.Stderr, "removed key %s for %q\n", k.ID, k.Name)
	}
	fmt.Fprintln(os.Stderr, reloadHint)
	return nil
}
