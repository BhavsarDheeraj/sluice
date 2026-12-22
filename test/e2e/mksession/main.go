// Command mksession is an e2e test helper: it opens the gateway database
// (which may be in use by a running gateway), makes email the superadmin (or,
// with -role admin or member, a delegated admin or a read-only member) and
// prints a fresh portal session as {"token","csrf"} JSON. It is the fast way
// for tests to be signed in without typing a password into the sign-in
// screen; the accounts it creates have no password.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

func main() {
	dataDir := flag.String("data", "", "gateway data dir")
	email := flag.String("email", "", "portal user email")
	role := flag.String("role", "superadmin", "superadmin, admin or member")
	flag.Parse()
	if err := run(*dataDir, *email, *role); err != nil {
		fmt.Fprintln(os.Stderr, "mksession:", err)
		os.Exit(1)
	}
}

func run(dataDir, email, role string) error {
	if dataDir == "" || email == "" {
		return fmt.Errorf("usage: mksession -data <dir> -email <email>")
	}
	st, err := store.Open(dataDir, os.Getenv("SLUICE_PROVIDER_ENCRYPTION_KEY"))
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	switch role {
	case "superadmin":
		if err := st.UpsertSuperadmin(ctx, email); err != nil {
			return err
		}
	case "admin", "member":
		if u, err := st.GetPortalUser(ctx, email); err != nil {
			return err
		} else if u == nil {
			if _, err := st.AddPortalUser(ctx, email, role, ""); err != nil {
				return err
			}
		} else if u.Role != role {
			if _, err := st.SetPortalUserRole(ctx, email, role); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unknown role %q", role)
	}
	token, csrf, err := st.CreateSession(ctx, email)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]string{"token": token, "csrf": csrf})
}
