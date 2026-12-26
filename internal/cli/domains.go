package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/scttymn/houston/internal/server"
)

func runDomainsList(file, projectFlag string, asJSON bool, stdout, stderr io.Writer) int {
	client, name, code := remote(file, projectFlag, true, stderr)
	if code != 0 {
		return code
	}
	ctx := context.Background()
	if asJSON {
		return printRaw(ctx, client, "/api/v1/projects/"+url.PathEscape(name)+"/domains", stdout, stderr)
	}
	d, err := client.Domains(ctx, name)
	if err != nil {
		return remoteFailed(err, stderr)
	}
	printProjectDomains(stdout, d)
	return 0
}

func runDomainsAdd(file, projectFlag, domain string, asJSON bool, stdout, stderr io.Writer) int {
	client, name, code := remote(file, projectFlag, true, stderr)
	if code != 0 {
		return code
	}
	d, err := client.AddDomain(context.Background(), name, domain)
	if err != nil {
		return remoteFailed(err, stderr)
	}
	return printDomainsResult(d, asJSON, stdout, stderr)
}

func runDomainsRemove(file, projectFlag, domain string, asJSON bool, stdout, stderr io.Writer) int {
	client, name, code := remote(file, projectFlag, true, stderr)
	if code != 0 {
		return code
	}
	d, err := client.RemoveDomain(context.Background(), name, domain)
	if err != nil {
		return remoteFailed(err, stderr)
	}
	return printDomainsResult(d, asJSON, stdout, stderr)
}

func runDomainsDefaultSubdomain(file, projectFlag, arg string, asJSON bool, stdout, stderr io.Writer) int {
	enabled, code := parseOnOff("default-subdomain", arg, stderr)
	if code != 0 {
		return code
	}
	client, name, code := remote(file, projectFlag, true, stderr)
	if code != 0 {
		return code
	}
	d, err := client.SetDefaultSubdomain(context.Background(), name, enabled)
	if err != nil {
		return remoteFailed(err, stderr)
	}
	return printDomainsResult(d, asJSON, stdout, stderr)
}

func runDomainsCloudflare(file, projectFlag, arg string, asJSON bool, stdout, stderr io.Writer) int {
	enabled, code := parseOnOff("cloudflare", arg, stderr)
	if code != 0 {
		return code
	}
	client, name, code := remote(file, projectFlag, true, stderr)
	if code != 0 {
		return code
	}
	d, err := client.SetCloudflareAutoConfig(context.Background(), name, enabled)
	if err != nil {
		return remoteFailed(err, stderr)
	}
	return printDomainsResult(d, asJSON, stdout, stderr)
}

func parseOnOff(subcommand, arg string, stderr io.Writer) (bool, int) {
	switch arg {
	case "on":
		return true, 0
	case "off":
		return false, 0
	default:
		fmt.Fprintf(stderr, "houston domains %s: %q isn't on or off\n", subcommand, arg)
		return false, exitUsage
	}
}

func printDomainsResult(d server.ProjectDomains, asJSON bool, stdout, stderr io.Writer) int {
	if asJSON {
		out, err := json.MarshalIndent(d, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "houston: %v\n", err)
			return exitFailure
		}
		fmt.Fprintln(stdout, string(out))
		return 0
	}
	printProjectDomains(stdout, d)
	return 0
}

func printProjectDomains(w io.Writer, d server.ProjectDomains) {
	for _, entry := range d.Domains {
		role := "custom"
		if entry.Default {
			role = "default"
		}
		line := fmt.Sprintf("%-34s %-8s %s", entry.Host, role, entry.State)
		if entry.Reason != "" {
			line += " (" + entry.Reason + ")"
		}
		fmt.Fprintln(w, strings.TrimRight(line, " "))
	}
	sub := "off"
	if d.DefaultSubdomain {
		sub = "on"
	}
	if d.DefaultHost != "" {
		sub += " (" + d.DefaultHost + ")"
	}
	fmt.Fprintf(w, "default-subdomain  %s\n", sub)
	cf := "manual"
	if d.CloudflareAutoConfig {
		cf = "auto"
	}
	fmt.Fprintf(w, "cloudflare         %s\n", cf)
}
