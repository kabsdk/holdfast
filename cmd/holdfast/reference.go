package main

import (
	"fmt"
	"html"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// referenceHTML is the manual's CLI reference (website/index.html, between the cli-reference markers): every command
// and flag as the command tree has them, so the manual cannot drift from the CLI. TestCLIReference fails when the
// manual's copy is stale, and writes it with -update.
func referenceHTML(root *cobra.Command) string {
	var b strings.Builder
	b.WriteString("\n<h4>Global flags</h4>\n<div class=\"tablebox\"><table class=\"ref\"><tbody>\n")
	root.PersistentFlags().VisitAll(func(f *pflag.Flag) {
		if f.Hidden {
			return
		}
		name, usage := flagSpec(f)
		fmt.Fprintf(&b, "<tr><td>%s</td><td>%s</td></tr>\n", html.EscapeString(name), html.EscapeString(usage))
	})
	b.WriteString("</tbody></table></div>\n")
	for _, top := range visible(root) {
		fmt.Fprintf(&b, "<details class=\"more\"><summary><code>%s</code> %s</summary>\n", html.EscapeString(top.CommandPath()), html.EscapeString(top.Short))
		b.WriteString("<div class=\"tablebox\"><table class=\"ref\"><tbody>\n")
		var rows func(c *cobra.Command)
		rows = func(c *cobra.Command) {
			if c.Runnable() {
				writeRow(&b, c)
			}
			for _, sub := range visible(c) {
				rows(sub)
			}
		}
		rows(top)
		b.WriteString("</tbody></table></div>\n</details>\n")
	}
	return b.String()
}

// visible is a command's subcommands as `holdfast help` lists them, without help and completion.
func visible(c *cobra.Command) []*cobra.Command {
	var out []*cobra.Command
	for _, sub := range c.Commands() {
		if sub.Hidden || sub.Name() == "help" || sub.Name() == "completion" {
			continue
		}
		out = append(out, sub)
	}
	slices.SortFunc(out, func(a, b *cobra.Command) int { return strings.Compare(a.Name(), b.Name()) })
	return out
}

func writeRow(b *strings.Builder, c *cobra.Command) {
	use := c.CommandPath()
	if _, args, ok := strings.Cut(c.Use, " "); ok {
		use += " " + args
	}
	fmt.Fprintf(b, "<tr><td>%s</td><td><p>%s</p>", html.EscapeString(use), html.EscapeString(c.Short))
	for _, para := range strings.Split(strings.TrimSpace(c.Long), "\n\n") {
		// The first paragraph of a long help often restates the short one; it is kept, as the CLI shows it.
		if para = strings.Join(strings.Fields(para), " "); para != "" {
			fmt.Fprintf(b, "<p>%s</p>", html.EscapeString(para))
		}
	}
	var flags []string
	c.NonInheritedFlags().VisitAll(func(f *pflag.Flag) {
		if f.Hidden || f.Name == "help" {
			return
		}
		name, usage := flagSpec(f)
		flags = append(flags, fmt.Sprintf("<li><code>%s</code> %s</li>", html.EscapeString(name), html.EscapeString(usage)))
	})
	if len(flags) > 0 {
		fmt.Fprintf(b, "<ul class=\"plain\">%s</ul>", strings.Join(flags, ""))
	}
	b.WriteString("</td></tr>\n")
}

// flagSpec is a flag as `--help` prints it: "-m, --reason string" and its usage, with a default that is not empty.
func flagSpec(f *pflag.Flag) (string, string) {
	varname, usage := pflag.UnquoteUsage(f)
	name := "--" + f.Name
	if f.Shorthand != "" {
		name = "-" + f.Shorthand + ", " + name
	}
	if varname != "" {
		name += " " + varname
	}
	switch f.DefValue {
	case "", "false", "0", "[]", "0s":
	default:
		usage += " (default " + f.DefValue + ")"
	}
	return name, usage
}
