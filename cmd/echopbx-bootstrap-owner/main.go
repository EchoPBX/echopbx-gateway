// echopbx-bootstrap-owner creates the first local account after applying DB
// migrations: a platform admin who owns tenant 1.
// It refuses to run once any user exists and never accepts a password on argv.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"syscall"

	"github.com/EchoPBX/echopbx-gateway/internal/config"
	"github.com/EchoPBX/echopbx-gateway/internal/extensions"
	"golang.org/x/term"
)

func main() {
	email := flag.String("email", "", "owner email address")
	name := flag.String("name", "", "owner display name")
	flag.Parse()
	if *email == "" || *name == "" {
		fmt.Fprintln(os.Stderr, "usage: ECHOPBX_ENV_FILE=... go run ./cmd/echopbx-bootstrap-owner -email owner@example.com -name 'PBX Owner'")
		os.Exit(2)
	}
	cfg, err := config.Load(os.Getenv("ECHOPBX_CONFIG"))
	if err != nil {
		fatal(err)
	}
	repo, err := extensions.New(*cfg)
	if err != nil {
		fatal(err)
	}
	if repo == nil {
		fatal(fmt.Errorf("database is not configured"))
	}
	defer repo.Close()
	fmt.Fprint(os.Stderr, "New owner password (12+ characters): ")
	password, err := term.ReadPassword(int(syscall.Stdin))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		fatal(err)
	}
	fmt.Fprint(os.Stderr, "Confirm password: ")
	confirm, err := term.ReadPassword(int(syscall.Stdin))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		fatal(err)
	}
	if string(password) != string(confirm) {
		fatal(fmt.Errorf("passwords do not match"))
	}
	user, err := repo.BootstrapOwner(context.Background(), *email, *name, string(password))
	for i := range password {
		password[i] = 0
	}
	for i := range confirm {
		confirm[i] = 0
	}
	if err != nil {
		fatal(err)
	}
	fmt.Printf("Created initial EchoPBX platform admin and Default tenant owner %s (%s). Keep this command and terminal session private.\n", user.Email, user.ID)
}
func fatal(err error) { fmt.Fprintln(os.Stderr, strings.TrimSpace(err.Error())); os.Exit(1) }
