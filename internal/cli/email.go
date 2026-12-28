package cli

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/mailconf"
)

func newEmailCmd() *cobra.Command {
	root := &cobra.Command{Use: "email", Args: cobra.NoArgs, Short: "Who hears of problems by email, and how it is sent"}
	rc := ownerFlags(root)
	root.RunE = func(cmd *cobra.Command, _ []string) error {
		var st struct {
			Set    bool     `json:"set"`
			OnHost bool     `json:"on_host"`
			From   string   `json:"from"`
			To     []string `json:"to"`
			Via    string   `json:"via"`
		}
		if err := rc.call(cmd.Context(), "GET", "/v1/email", nil, &st); err != nil {
			return err
		}
		w := cmd.OutOrStdout()
		if !st.Set {
			_, err := fmt.Fprintln(w, "Nobody is emailed. Set it up: zyphron email set --help")
			return err
		}
		where := ""
		if st.OnHost {
			where = ", as /etc/zyphron/zyphron.env says"
		}
		_, err := fmt.Fprintf(w, "From %s to %s through %s%s.\n", st.From, strings.Join(st.To, ", "), st.Via, where)
		return err
	}

	set := &cobra.Command{Use: "set", Args: cobra.NoArgs, Short: "Set email up; it is stored only after a test email went out",
		Example: `  zyphron email set --from ops@example.com --to you@example.com --smtp smtp.example.com --user ops@example.com --secret-file password.txt
  zyphron email set --from ops@example.com --to you@example.com --resend --secret-file key.txt`}
	sc := ownerFlags(set)
	var f mailconf.Form
	var resend bool
	var file string
	fl := set.Flags()
	fl.StringVar(&f.From, "from", "", "sender (required)")
	fl.StringVar(&f.To, "to", "", "recipients, comma-separated (required)")
	fl.StringVar(&f.Server, "smtp", "", "mail server, host or host:port (port 465 speaks TLS at once, others STARTTLS)")
	fl.StringVar(&f.User, "user", "", "user at the mail server")
	fl.BoolVar(&resend, "resend", false, "send through Resend instead")
	fl.StringVar(&file, "secret-file", "", "file with the mail server's password or the Resend key (- for stdin)")
	set.MarkFlagsMutuallyExclusive("smtp", "resend")
	set.RunE = func(cmd *cobra.Command, _ []string) error {
		if file != "" {
			var b []byte
			var err error
			if file == "-" {
				b, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), 64<<10))
			} else {
				b, err = os.ReadFile(file) //nolint:gosec // an owner-given path
			}
			if err != nil {
				return err
			}
			if f.Password = strings.TrimSpace(string(b)); resend {
				f.ResendKey, f.Password = f.Password, ""
			}
		}
		if err := sc.call(cmd.Context(), "PUT", "/v1/email", f, nil); err != nil {
			return err
		}
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "Email is set up. A test email is on its way.")
		return err
	}

	test := &cobra.Command{Use: "test", Args: cobra.NoArgs, Short: "Send a test email"}
	tc := ownerFlags(test)
	test.RunE = func(cmd *cobra.Command, _ []string) error {
		return tc.call(cmd.Context(), "POST", "/v1/email/test", nil, nil)
	}
	remove := &cobra.Command{Use: "remove", Args: cobra.NoArgs, Short: "Stop emailing"}
	dc := ownerFlags(remove)
	remove.RunE = func(cmd *cobra.Command, _ []string) error {
		return dc.call(cmd.Context(), "DELETE", "/v1/email", nil, nil)
	}
	root.AddCommand(set, test, remove)
	return root
}
