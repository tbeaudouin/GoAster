// Package telegramcommands contains the canonical GoAster Telegram command
// catalog shared by the adapter, local help, and the runtime agent reference.
package telegramcommands

import (
	"fmt"
	"strings"
)

const (
	HelpCommand              = "/help"
	StopCommand              = "/stop"
	RestartCommand           = "/restart"
	LoginCommand             = "/login"
	LoginSubscription        = "openaisubscription"
	LoginClaude              = "claudeapikey"
	LoginAPIKey              = "openaiapikey"
	StartCommand             = "/start"
	PairCommand              = "/pair"
	ClearCommand             = "/clear"
	ModelCommand             = "/m"
	BackgroundCommand        = "/background"
	EnvironmentCommand       = "/env"
	GetEnvironmentCommand    = "/getenv"
	CommandReferenceToolName = "telegram_command_reference"
)

// Command describes one supported Telegram slash command. Name is its
// canonical spelling without a leading slash. Aliases contains additional
// manually accepted command spellings; MenuDescription is empty when Telegram
// cannot register the command in its native menu.
type Command struct {
	Name            string
	Aliases         []string
	Usage           string
	HelpDescription string
	MenuDescription string
	Access          string
}

// MenuCommand is the setMyCommands representation accepted by Telegram.
type MenuCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

var catalog = []Command{
	{
		Name:            "help",
		Usage:           "/help",
		HelpDescription: "Show available commands.",
		MenuDescription: "Show available commands",
		Access:          "Before pairing, private chats. After pairing, the paired account in private chats, groups, and supergroups. Commands may address this bot by username.",
	},
	{
		Name:            "stop",
		Usage:           "/stop",
		HelpDescription: "Cancel this chat's active turn.",
		MenuDescription: "Cancel the current agent turn",
		Access:          "Paired account only, in the same chat and Telegram topic as the active turn. Use in a private chat, group, or supergroup.",
	},
	{
		Name: "restart", Usage: "/restart", HelpDescription: "Restart the idle agent.", MenuDescription: "Restart the idle agent", Access: "Paired account only. Use /restart without attachments; active work must finish first.",
	},
	{
		Name:            "login",
		Usage:           LoginCommand + " [" + LoginSubscription + "|" + LoginAPIKey + "|" + LoginClaude + "]",
		HelpDescription: "Choose OpenAI subscription, OpenAI API-key, or Claude API-key authentication for this instance.",
		MenuDescription: "Choose model authentication",
		Access:          "Paired account only, private chat only. Without an argument, shows usage. No attachments. Subscription starts device sign-in; use /stop to cancel. API-key modes require OPENAI_API_KEY or ANTHROPIC_API_KEY saved through /env.",
	},
	{
		Name:            "start",
		Usage:           "/start",
		HelpDescription: "Show pairing or readiness guidance.",
		MenuDescription: "Show pairing or readiness guidance",
		Access:          "Before pairing, bare /start gives guidance in private chats; /start CODE is ignored. After pairing, the paired account can use /start or /start CODE in a private chat, group, or supergroup for readiness guidance. /start CODE never pairs or forwards the code.",
	},
	{
		Name:            "pair",
		Usage:           "/pair CODE",
		HelpDescription: "Pair with a one-time code or show readiness guidance.",
		MenuDescription: "Pair this account with GoAster",
		Access:          "Pairing requires a private chat. Before pairing, /pair CODE consumes the one-time code for the first valid account; bare /pair gives instructions. After pairing, the paired account can use /pair in a private chat, group, or supergroup for readiness guidance; it does not expose or forward a code.",
	},
	{
		Name:            "clear",
		Usage:           "/clear [n]",
		HelpDescription: "Clear this chat's history.",
		MenuDescription: "Clear this chat's history",
		Access:          "Paired account only, in a private chat, group, or supergroup. Without an argument it clears the chat's shared history; a positive count removes recent user turns. History is shared across Telegram topics. Attachments are not accepted.",
	},
	{
		Name:            "m",
		Usage:           "/m [MODEL_OR_ALIAS]",
		HelpDescription: "Show or select this chat's model.",
		MenuDescription: "Show or select this chat's model",
		Access:          "Paired account only, in a private chat, group, or supergroup. Use /m to view the current model or /m MODEL_OR_ALIAS to select one; attachments are not accepted.",
	},
	{
		Name: "background", Usage: "/background confirm|decline|status ID",
		HelpDescription: "Confirm or decline a persistent reasoning run; status shows the latest checklist or final result.",
		MenuDescription: "Manage persistent reasoning runs",
		Access:          "Paired account only, in the original chat and Telegram topic. No attachments.",
	},
	{
		Name:            "env",
		Usage:           "/env (attach goaster.env)",
		HelpDescription: "Preview settings changes; reply ACCEPT to apply.",
		MenuDescription: "Preview an environment update",
		Access:          "Paired account only, private chat only. Attach a document named goaster.env to /env in the same message, review the preview, then reply exactly ACCEPT.",
	},
	{
		Name:            "getenv",
		Usage:           "/getenv",
		HelpDescription: "Send the saved goaster.env file.",
		MenuDescription: "Download saved environment settings",
		Access:          "Paired account only, private chat only.",
	},
}

const referenceSharedBehavior = "Before pairing, /help and bare /start provide guidance in private chats; pairing requires a private chat. After pairing, only the paired account can use the bot, and bare /start or /pair provide readiness guidance in private chats, groups, and supergroups. " +
	"Telegram topics in the same chat share conversation history and model settings. /login, /env, ACCEPT, and /getenv require a private chat. All commands accept an @username suffix matching this bot; commands addressed to another bot are ignored."

// Catalog returns the supported commands in their stable display order.
func Catalog() []Command {
	commands := make([]Command, len(catalog))
	for index, command := range catalog {
		commands[index] = cloneCommand(command)
	}
	return commands
}

// Menu returns the canonical command list for Telegram's native menu.
func Menu() []MenuCommand {
	commands := make([]MenuCommand, 0, len(catalog))
	for _, command := range catalog {
		if command.MenuDescription == "" {
			continue
		}
		commands = append(commands, MenuCommand{Command: command.Name, Description: command.MenuDescription})
	}
	return commands
}

// Dispatch identifies the command at the start of text. It returns the
// canonical command for a primary name or a manually accepted alias and does
// not treat Telegram @bot_username mentions as aliases.
func Dispatch(text string) (Command, bool) {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 {
		return Command{}, false
	}
	token := fields[0]
	for _, command := range catalog {
		if token == "/"+command.Name {
			return cloneCommand(command), true
		}
		for _, alias := range command.Aliases {
			if token == "/"+alias {
				return cloneCommand(command), true
			}
		}
	}
	return Command{}, false
}

// HelpText renders the user-facing help text from the catalog.
func HelpText() string {
	lines := make([]string, 0, len(catalog))
	for _, command := range catalog {
		lines = append(lines, fmt.Sprintf("%s: %s", command.Usage, command.HelpDescription))
	}
	return strings.Join(lines, "\n")
}

// Reference renders the command reference from the catalog in the running
// GoAster binary. Callers should render it when requested instead of caching
// it in the user's artefact workspace.
func Reference() string {
	var reference strings.Builder
	reference.WriteString("# GoAster Telegram command reference\n\n")
	reference.WriteString("This reference is generated from the Telegram command catalog in the running GoAster binary for this request. It is authoritative for that binary; do not consult a public repository or assume another installation has the same commands.\n\n")
	for _, command := range catalog {
		fmt.Fprintf(&reference, "## %s\n\n", command.Usage)
		fmt.Fprintf(&reference, "- Primary command: `/%s`\n", command.Name)
		fmt.Fprintf(&reference, "- Aliases: %s\n", formatAliases(command.Aliases))
		fmt.Fprintf(&reference, "- Description: %s\n", command.HelpDescription)
		fmt.Fprintf(&reference, "- Access requirements: %s\n", command.Access)
		if command.MenuDescription != "" {
			reference.WriteString("- Native Telegram menu: yes\n")
		} else {
			reference.WriteString("- Native Telegram menu: no\n")
		}
		reference.WriteString("\n")
	}
	reference.WriteString("## Shared behavior\n\n")
	reference.WriteString(referenceSharedBehavior)
	reference.WriteByte('\n')
	return reference.String()
}

func cloneCommand(command Command) Command {
	command.Aliases = append([]string(nil), command.Aliases...)
	return command
}

func formatAliases(aliases []string) string {
	if len(aliases) == 0 {
		return "none"
	}
	formatted := make([]string, len(aliases))
	for index, alias := range aliases {
		formatted[index] = "`/" + alias + "`"
	}
	return strings.Join(formatted, ", ")
}
