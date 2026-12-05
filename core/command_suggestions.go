package core

import (
	"maps"
	"regexp"
	"slices"
	"strings"
)

var sharedChatCommandNames = []string{
	"switch_chat", "switch_model", "switch_reasoning", "now", "permissions", "progress",
	"goal", "codex",
}

var slashCommandToken = regexp.MustCompile(`^[\p{L}\p{N}_-]+$`)

func (e *Engine) replySharedCommandHint(p Platform, msg *Message, input string, args []string, skills *SkillRegistry) bool {
	if _, enabled := e.sharedWorkflow(p, msg.UserID); !enabled || !slashCommandToken.MatchString(input) {
		return false
	}
	matches := make(map[string]struct{})
	admin := e.isAdmin(msg.UserID)
	consider := func(name, spelling string) {
		if !isCommandTypo(input, spelling) || e.commandDisabledFor(msg.UserID, strings.ToLower(name)) ||
			(!admin && isPrivilegedCommandInvocation(name, args)) {
			return
		}
		matches["`/"+name+"`"] = struct{}{}
	}
	for _, command := range builtinCommands {
		if command.id == "workspace" {
			continue
		}
		for _, alias := range command.names {
			consider(command.id, alias)
		}
	}
	for _, name := range sharedChatCommandNames {
		consider(name, name)
	}
	consider("switch_chat", "resume")
	if _, ok := p.(FileSender); ok {
		consider("bug_collect", "bug_collect")
	}
	for _, command := range e.commands.ListAll() {
		if slashCommandToken.MatchString(command.Name) {
			consider(command.Name, command.Name)
		}
	}
	if skills != nil {
		for _, skill := range skills.ListAll() {
			if slashCommandToken.MatchString(skill.Name) {
				consider(skill.Name, skill.Name)
			}
		}
	}
	if len(matches) > 0 && len(matches) <= 3 {
		names := strings.Join(slices.Sorted(maps.Keys(matches)), ", ")
		e.reply(p, msg.ReplyCtx, e.i18n.Tf(MsgCommandSuggestion, names))
		return true
	}
	message := e.i18n.T(MsgCommandCheckSpelling)
	if !e.commandDisabledFor(msg.UserID, "help") {
		message += " " + e.i18n.T(MsgCommandSeeHelp)
	}
	e.reply(p, msg.ReplyCtx, message)
	return true
}

// isCommandTypo recognizes one insertion, deletion, substitution, or adjacent
// transposition, as well as the familiar hyphen/underscore spelling.
func isCommandTypo(input, name string) bool {
	if len(input) < 2 || input == strings.ToLower(name) {
		return false
	}
	a, b := []rune(normalizeCommandName(input)), []rune(normalizeCommandName(name))
	if len(a) > len(b) {
		a, b = b, a
	}
	if len(b)-len(a) > 1 {
		return false
	}
	i := 0
	for i < len(a) && a[i] == b[i] {
		i++
	}
	if len(a) != len(b) {
		return slices.Equal(a[i:], b[i+1:])
	}
	if i == len(a) || slices.Equal(a[i+1:], b[i+1:]) {
		return true
	}
	return i+1 < len(a) && a[i] == b[i+1] && a[i+1] == b[i] && slices.Equal(a[i+2:], b[i+2:])
}
