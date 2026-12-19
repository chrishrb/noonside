package cmd

import (
	"bufio"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

var (
	loginURL     string
	loginAuthURL string
	loginEmail   string
	loginProfile string
	loginLogout  bool
)

var loginCmd = &cobra.Command{
	Use:   "login --url https://<host>",
	Short: "Sign in to an installation for `noonside mcp` (stores a refresh token, never the password)",
	Long: `Signs in to a noonside installation through its Auth server (GoTrue) and
stores the refresh token in the user's config directory (mode 0600), for
` + "`noonside mcp`" + `. The password is read from a prompt (or stdin) and not stored.
--profile keeps several installations apart (e.g. local and prod).`,
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		path, err := credentialsPath(loginProfile)
		if err != nil {
			return err
		}
		if loginLogout {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
			fmt.Fprintln(os.Stderr, "Signed out:", path)
			return nil
		}
		base, err := normalizeURL(loginURL)
		if err != nil {
			return err
		}
		authURL := base + "/auth/v1"
		if loginAuthURL != "" {
			if authURL, err = normalizeURL(loginAuthURL); err != nil {
				return err
			}
		}
		email := loginEmail
		if email == "" {
			fmt.Fprint(os.Stderr, "Email: ")
			line, err := bufio.NewReader(os.Stdin).ReadString('\n')
			if err != nil && line == "" {
				return fmt.Errorf("read email: %w", err)
			}
			email = strings.TrimSpace(line)
		}
		password, err := readPassword()
		if err != nil {
			return err
		}
		client := &http.Client{Timeout: 30 * time.Second}
		t, err := goTrueToken(cmd.Context(), client, authURL, "password", map[string]string{"email": email, "password": password})
		if err != nil {
			return err
		}
		c := &remoteCredentials{URL: base, AuthURL: authURL}
		c.apply(t)
		if err := withLock(path, func() error { return writeCredentials(path, c) }); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Signed in to %s; credentials in %s\n", base, path)
		return nil
	},
}

func init() {
	rootCmd.AddCommand(loginCmd)
	loginCmd.Flags().StringVar(&loginURL, "url", "", "the installation's public URL, e.g. https://app.example.com")
	loginCmd.Flags().StringVar(&loginAuthURL, "auth-url", "", "the Auth server (GoTrue) if not at <url>/auth/v1, e.g. http://127.0.0.1:9999 locally")
	loginCmd.Flags().StringVar(&loginEmail, "email", "", "account email (prompted if empty)")
	loginCmd.Flags().StringVar(&loginProfile, "profile", "default", "credentials profile")
	loginCmd.Flags().BoolVar(&loginLogout, "logout", false, "delete the stored credentials instead")
}
