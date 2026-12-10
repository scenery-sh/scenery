package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"scenery.sh/docs"
)

const (
	helpManifestKind = "scenery.help"
)

type helpRootGroup struct {
	Name    string
	Entries []helpRootEntry
}

type helpRootEntry struct {
	Command string
	Summary string
}

type helpReferenceGroup struct {
	Name     string
	Commands []string
}

type helpCommandEntry struct {
	Command              string                    `json:"command"`
	Group                string                    `json:"group"`
	Summary              string                    `json:"summary"`
	Usage                []string                  `json:"usage"`
	Subcommands          []string                  `json:"subcommands,omitempty"`
	Flags                []string                  `json:"flags,omitempty"`
	RequiredCombinations []helpRequiredCombination `json:"required_combinations,omitempty"`
	SideEffectClass      string                    `json:"side_effect_class,omitempty"`
	AppRootRequirement   string                    `json:"app_root_requirement,omitempty"`
	OutputSchemas        []helpOutputSchema        `json:"output_schemas,omitempty"`
	CommonExitCategories []helpExitCategory        `json:"common_exit_categories,omitempty"`
	RelatedCommands      []string                  `json:"related_commands,omitempty"`
	Notes                []string                  `json:"notes,omitempty"`
	JSON                 bool                      `json:"json"`
	Stability            string                    `json:"stability"`
}

type helpRequiredCombination struct {
	When          string   `json:"when"`
	Requires      []string `json:"requires,omitempty"`
	ConflictsWith []string `json:"conflicts_with,omitempty"`
}

type helpOutputSchema struct {
	Mode           string `json:"mode"`
	Kind           string `json:"kind"`
	SchemaRevision string `json:"schema_revision"`
}

type helpExitCategory struct {
	Category       string `json:"category"`
	ExitCode       int    `json:"exit_code"`
	DiagnosticCode string `json:"diagnostic_code,omitempty"`
}

type helpManifest struct {
	cliPayloadIdentity
	Commands []helpCommandEntry `json:"commands"`
}

func helpCommand(args []string) error {
	return writeHelp(os.Stdout, args)
}

func writeHelp(w io.Writer, args []string) error {
	topics, jsonOutput, agentGuide, err := parseHelpCommandArgs(withoutHelpFlags(args))
	if err != nil {
		return err
	}
	if agentGuide {
		if jsonOutput {
			return writeCLIJSON(w, map[string]any{
				"format": "markdown",
				"source": "docs/agent-guide.md",
				"guide":  docs.AgentGuide,
			})
		}
		_, err := io.WriteString(w, docs.AgentGuide)
		return err
	}
	if len(topics) == 0 {
		if jsonOutput {
			return writeHelpJSON(w)
		}
		writeRootHelp(w)
		return nil
	}
	if len(topics) == 1 && topics[0] == "all" {
		if jsonOutput {
			return writeHelpJSON(w)
		}
		writeHelpAll(w)
		return nil
	}
	entry, ok := findHelpCommand(topics)
	if !ok {
		return fmt.Errorf("invalid_request: unknown help topic %q; %s", strings.Join(topics, " "), unknownWordHint(topics[0], builtinCommandNames(), "scenery help"))
	}
	if jsonOutput {
		return writeScopedHelpJSON(w, entry)
	}
	writeCommandHelp(w, entry)
	return nil
}

func parseHelpCommandArgs(args []string) ([]string, bool, bool, error) {
	jsonOutput := false
	agentGuide := false
	flags := newCLIFlagSet("help")
	registerJSONOutput(flags, &jsonOutput)
	flags.BoolVar(&agentGuide, "agent", false, "")
	topics, err := parseCLIFlags(flags, args)
	if err != nil {
		return nil, false, false, fmt.Errorf("invalid_request: %w", err)
	}
	if agentGuide && len(topics) > 0 {
		return nil, false, false, usageErrorf("help --agent does not accept a topic")
	}
	return topics, jsonOutput, agentGuide, nil
}

func helpCommandDescriptor(entry helpCommandEntry) helpCommandEntry {
	entry.OutputSchemas = append([]helpOutputSchema(nil), entry.OutputSchemas...)
	for index := range entry.OutputSchemas {
		identity := newCLIPayloadIdentity(entry.OutputSchemas[index].Kind)
		entry.OutputSchemas[index].SchemaRevision = identity.SchemaRevision
	}
	return entry
}

func helpCommandDescriptors(entries []helpCommandEntry) []helpCommandEntry {
	descriptors := make([]helpCommandEntry, 0, len(entries))
	for _, entry := range entries {
		descriptors = append(descriptors, helpCommandDescriptor(entry))
	}
	return descriptors
}

func writeScopedHelpJSON(w io.Writer, entry helpCommandEntry) error {
	manifest := helpManifest{
		cliPayloadIdentity: newCLIPayloadIdentity(helpManifestKind),
		Commands:           []helpCommandEntry{helpCommandDescriptor(entry)},
	}
	return writeCLIJSON(w, manifest)
}

func helpEntryAcceptsTail(entry helpCommandEntry, topic string) bool {
	if topic == entry.Command {
		return true
	}
	tail := strings.TrimSpace(strings.TrimPrefix(topic, entry.Command))
	if tail == topic || tail == "" {
		return false
	}
	subcommand, _, _ := strings.Cut(tail, " ")
	for _, candidate := range entry.Subcommands {
		if candidate == subcommand {
			return true
		}
	}
	return false
}

func findHelpCommand(parts []string) (helpCommandEntry, bool) {
	if len(parts) > 0 {
		parts = append([]string(nil), parts...)
		parts[0] = canonicalCommandName(parts[0])
	}
	topic := strings.TrimSpace(strings.Join(parts, " "))
	var selected helpCommandEntry
	found := false
	for _, entry := range helpCommands {
		if helpEntryAcceptsTail(entry, topic) && (!found || len(entry.Command) > len(selected.Command)) {
			selected = entry
			found = true
		}
	}
	return selected, found
}

func writeRootHelp(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Scenery - build, run, and inspect app services.")
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Usage:")
	_, _ = fmt.Fprintln(w, "  scenery <command> [args] [flags]")
	_, _ = fmt.Fprintln(w, "  scenery help <command> [-o human|json]")
	_, _ = fmt.Fprintln(w, "  scenery <command> -h|--help")
	_, _ = fmt.Fprintln(w, "  scenery help all")
	_, _ = fmt.Fprintln(w, "  scenery help --agent [-o json]")
	_, _ = fmt.Fprintln(w, "  scenery help -o json")
	for _, group := range rootHelpGroups {
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintf(w, "%s:\n", group.Name)
		for _, entry := range group.Entries {
			_, _ = fmt.Fprintf(w, "  %-10s %s\n", entry.Command, entry.Summary)
		}
	}
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, `Use "scenery help <command>" for flags and subcommands.`)
	_, _ = fmt.Fprintln(w, `Use "scenery help --agent" for the concise AI-agent guide (.scn conventions & CLI/MCP workflow).`)
}

func writeHelpAll(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Scenery command reference")
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Usage:")
	_, _ = fmt.Fprintln(w, "  scenery <command> [args] [flags]")
	_, _ = fmt.Fprintln(w, "  scenery help <command> [-o human|json]")
	for _, group := range helpReferenceGroups {
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintf(w, "%s:\n", group.Name)
		for _, command := range group.Commands {
			_, _ = fmt.Fprintf(w, "  %s\n", command)
		}
	}
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, `Use "scenery help <command>" for exact human-readable flags.`)
	_, _ = fmt.Fprintln(w, `Use "scenery help <command> -o json" for one machine-readable command descriptor.`)
	_, _ = fmt.Fprintln(w, `Use "scenery help --agent" for the concise AI-agent guide (.scn conventions & CLI/MCP workflow).`)
	_, _ = fmt.Fprintln(w, `Use "scenery help -o json" for the machine-readable command manifest.`)
}

func writeCommandHelp(w io.Writer, entry helpCommandEntry) {
	_, _ = fmt.Fprintln(w, entry.Summary)
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Usage:")
	for _, usage := range entry.Usage {
		_, _ = fmt.Fprintf(w, "  %s\n", usage)
	}
	if len(entry.Subcommands) > 0 {
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintln(w, "Commands:")
		for _, subcommand := range entry.Subcommands {
			_, _ = fmt.Fprintf(w, "  %s\n", subcommand)
		}
	}
	if len(entry.Flags) > 0 {
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintln(w, "Flags:")
		for _, flag := range entry.Flags {
			_, _ = fmt.Fprintf(w, "  %s\n", flag)
		}
	}
	if len(entry.Notes) > 0 {
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintln(w, "Notes:")
		for _, note := range entry.Notes {
			_, _ = fmt.Fprintf(w, "  %s\n", note)
		}
	}
}

func writeHelpJSON(w io.Writer) error {
	manifest := helpManifest{
		cliPayloadIdentity: newCLIPayloadIdentity(helpManifestKind),
		Commands:           helpCommandDescriptors(helpCommands),
	}
	return writeCLIJSON(w, manifest)
}
