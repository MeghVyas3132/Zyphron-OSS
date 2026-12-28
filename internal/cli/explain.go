package cli

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

func newExplainCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "explain [question]", Short: "Ask about the server in plain words (needs a language model: dashboard, Settings)",
		Long: `Ask about the server in plain words, or have an incident explained.
A language model you connected in the dashboard's settings answers from what
Zyphron recorded. It only reads, and nothing acts on what it says.`,
		Example: `  zyphron explain "why did shop/web restart last night?"
  zyphron explain --incident 1234`}
	c := ownerFlags(cmd)
	var incident string
	cmd.Flags().StringVar(&incident, "incident", "", "explain this incident (its number is in zyphron incidents --json)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		q := map[string]any{"question": strings.Join(args, " ")}
		if incident != "" {
			id, err := strconv.ParseInt(incident, 10, 64)
			if err != nil {
				return errors.New("--incident takes a number")
			}
			q["incident"] = id
		} else if len(args) == 0 {
			return errors.New("ask something, or give --incident")
		}
		var out struct{ Answer, Model string }
		if err := c.call(cmd.Context(), "POST", "/v1/explain", q, &out); err != nil {
			return err
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\n\n(written by %s, which can be wrong; zyphron incidents and zyphron events hold the facts)\n", out.Answer, out.Model)
		return err
	}
	return cmd
}
