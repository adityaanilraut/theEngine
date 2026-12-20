package main

import (
	"bufio"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/config"
)

func reviewProject(in io.Reader, out io.Writer, cwd string, project config.Config) bool {
	fmt.Fprintf(out, "Project settings in %q (.theengine/config.json)\n", cwd)
	if project.BaseURL != "" {
		fmt.Fprintf(out, "  Model endpoint %q\n", endpointOrigin(project.BaseURL))
	}
	if project.SearchURL != "" {
		fmt.Fprintf(out, "  Search endpoint %q\n", endpointOrigin(project.SearchURL))
	}
	if project.APIKey != "" {
		fmt.Fprintln(out, "  Overrides the model API key")
	}
	if project.Permission != "" {
		fmt.Fprintf(out, "  Permission mode %q\n", project.Permission)
	}
	if project.LSP {
		fmt.Fprintln(out, "  Enables local language server processes")
	}
	for _, path := range project.WorkspaceDirs {
		fmt.Fprintf(out, "  Additional workspace %q\n", path)
	}
	for _, rule := range project.Allow {
		fmt.Fprintf(out, "  Allow %q\n", rule)
	}
	for _, name := range slices.Sorted(maps.Keys(project.Profiles)) {
		fmt.Fprintf(out, "  Agent profile %q (read-only %t)\n", name, project.Profiles[name].Readonly)
	}
	for _, command := range project.Verify {
		fmt.Fprintf(out, "  Run after edits %q\n", command)
	}
	for _, name := range slices.Sorted(maps.Keys(project.MCPServers)) {
		server := project.MCPServers[name]
		if server.URL != "" {
			fmt.Fprintf(out, "  MCP %q connects to %q\n", name, endpointOrigin(server.URL))
		} else {
			fmt.Fprintf(out, "  MCP %q starts %q with %d arguments\n", name, server.Command, len(server.Args))
		}
	}
	fmt.Fprint(out, "Trust all project settings for this run? Without trust, only deny rules apply. [y/N] ")
	answer, err := bufio.NewReader(in).ReadString('\n')
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true
	}
	return false
}

// Avoid printing URL credentials, paths or query strings in a trust prompt.
func endpointOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "(invalid endpoint)"
	}
	return u.Scheme + "://" + u.Host
}
