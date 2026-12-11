package main

import (
	"fmt"
	"log"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxComment is how long a VM's comment may be, in characters.
const maxComment = 120

// cmdComment says what a VM is for: the rest of the line, or nothing to
// clear it. Like public, for its owner or an admin.
func (b *Box) cmdComment(o output, user string, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: ssh %s comment <name> [text]", b.name)
	}
	comment := strings.Join(args[1:], " ")
	if utf8.RuneCountInString(comment) > maxComment {
		return fmt.Errorf("a comment is at most %d characters", maxComment)
	}
	if strings.ContainsFunc(comment, unicode.IsControl) {
		return fmt.Errorf("a comment is one line of text")
	}
	return b.label(o, user, args[0], func(v *VM) { v.Comment = comment })
}

// cmdEmoji marks a VM with an emoji in the panel, or with none.
func (b *Box) cmdEmoji(o output, user string, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return fmt.Errorf("usage: ssh %s emoji <name> [emoji]", b.name)
	}
	emoji := ""
	if len(args) == 2 {
		emoji = args[1]
	}
	if emoji != "" && !isEmoji(emoji) {
		return fmt.Errorf("%q is not one emoji", emoji)
	}
	return b.label(o, user, args[0], func(v *VM) { v.Emoji = emoji })
}

// isEmoji is a loose check: a few characters, none of them a letter, a
// digit, a space or a control. Joined emoji (a family, a flag) pass.
func isEmoji(s string) bool {
	if len(s) > 32 || utf8.RuneCountInString(s) > 8 {
		return false
	}
	for _, r := range s {
		if r < 0x80 || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// label changes the comment or the emoji of the VM name with set.
func (b *Box) label(o output, user, name string, set func(*VM)) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, err := b.manageable(user, b.keys.Admin(user), name)
	if err != nil {
		return err
	}
	set(&v)
	if err := b.store.SetLabel(v.Name, v.Comment, v.Emoji); err != nil {
		return err
	}
	log.Printf("%s: labeled %s %q %q%s", user, v.Name, v.Emoji, v.Comment, whose(user, v, "is"))
	text := v.Name
	if v.Emoji != "" {
		text = v.Emoji + " " + text
	}
	if v.Comment != "" {
		text += ": " + v.Comment
	}
	o.print(b.vmJSON(v), text+whose(user, v, "is")+"\n")
	return nil
}
