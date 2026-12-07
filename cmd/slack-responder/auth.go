package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"app/internal/config"
	"app/internal/t3"
)

func defaultConfigPath(name string) string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return name
	}

	return filepath.Join(dir, "slack-responder", name)
}

func authCommand() *cli.Command {
	stateFlag := &cli.StringFlag{Name: "state-file", Value: defaultConfigPath("t3-auth-state.json"), Usage: "where the pending flow is kept (holds the PKCE verifier)"}

	return &cli.Command{
		Name:  "t3-auth",
		Usage: "Obtain a T3 MCP bearer token (OAuth with PKCE, approved in a browser)",
		Commands: []*cli.Command{
			{
				Name:  "begin",
				Usage: "Register a client and print the approval link",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "origin", Required: true, Usage: "T3 origin the browser and the adapter both reach, e.g. http://127.0.0.1:3773"},
					&cli.StringFlag{Name: "redirect-uri", Value: t3.DefaultRedirectURI},
					stateFlag,
				},
				Action: authBegin,
			},
			{
				Name:  "finish",
				Usage: "Exchange the browser's redirect URL for a token",
				Flags: []cli.Flag{
					stateFlag,
					&cli.StringFlag{Name: "token-file", Value: defaultConfigPath("t3-token")},
					&cli.StringFlag{Name: "redirect-url", Usage: "the full URL the browser was redirected to; - reads it from stdin"},
					&cli.StringFlag{Name: "redirect-url-file", Usage: "a file holding the redirect URL"},
				},
				Action: authFinish,
			},
		},
	}
}

func writePrivate(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	return os.WriteFile(path, data, 0o600)
}

func authBegin(ctx context.Context, cmd *cli.Command) error {
	client := &http.Client{Timeout: 15 * time.Second}

	st, link, err := t3.BeginAuth(ctx, client, cmd.String("origin"), cmd.String("redirect-uri"))
	if err != nil {
		return err
	}

	raw, _ := json.MarshalIndent(st, "", "  ")
	if err := writePrivate(cmd.String("state-file"), raw); err != nil {
		return fmt.Errorf("save auth state: %w", err)
	}

	fmt.Fprintf(os.Stderr, `Registered client %s for %s. Full steps: docs/t3-mcp-auth.md

1. On the T3 host, issue a sign-in code. The full-access level needs the standard scopes:
     t3 auth pairing create --ttl 10m --label slack-responder
2. Open the link below, paste the code, and choose the level matching t3.runtime_mode
   (full access for full-access threads; Supervised only allows approval-required).
3. The browser is sent to %s, which may not load. Copy the full URL from the address bar and run:
     slack-responder t3-auth finish --redirect-url '<url>'

`, st.ClientID, st.Resource, st.RedirectURI)
	fmt.Println(link)

	return nil
}

func authFinish(ctx context.Context, cmd *cli.Command) error {
	raw, err := os.ReadFile(cmd.String("state-file"))
	if err != nil {
		return fmt.Errorf("read auth state (run t3-auth begin first): %w", err)
	}

	var st t3.AuthState
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("decode auth state: %w", err)
	}

	redirect := cmd.String("redirect-url")
	switch {
	case cmd.String("redirect-url-file") != "":
		b, err := os.ReadFile(cmd.String("redirect-url-file"))
		if err != nil {
			return err
		}
		redirect = string(b)
	case redirect == "-":
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		redirect = string(b)
	}
	if strings.TrimSpace(redirect) == "" {
		return errors.New("pass --redirect-url or --redirect-url-file")
	}

	tok, err := t3.FinishAuth(ctx, &http.Client{Timeout: 15 * time.Second}, st, redirect)
	if err != nil {
		return err
	}

	tokenFile := cmd.String("token-file")
	if err := writePrivate(tokenFile, []byte(tok.AccessToken+"\n")); err != nil {
		return fmt.Errorf("save token: %w", err)
	}

	// The responder warns in its log before this expiry.
	expiryFile := config.TokenExpiryFile(tokenFile)
	expiry := "unknown"
	if tok.ExpiresIn > 0 {
		expires := time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
		if err := writePrivate(expiryFile, []byte(expires.UTC().Format(time.RFC3339)+"\n")); err != nil {
			return fmt.Errorf("save token expiry: %w", err)
		}
		expiry = expires.Format(time.DateOnly)
	} else {
		// A recorded expiry belongs to the previous token.
		os.Remove(expiryFile)
	}
	os.Remove(cmd.String("state-file"))
	fmt.Fprintf(os.Stderr, "Saved the T3 token for %s to %s (expires %s, scope %q). There is no refresh token: approve again before it expires.\n",
		st.Resource, tokenFile, expiry, tok.Scope)

	return nil
}
