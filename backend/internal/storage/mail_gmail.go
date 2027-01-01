package storage

import "strings"

// GmailMessageHasOtherLabels reports whether a message carries any Gmail label
// other than \All. Messages in "[Gmail]/All Mail" with another label are
// already represented in their label folders and must not be duplicated into
// the archive.
func GmailMessageHasOtherLabels(labels []string) bool {
	for _, raw := range labels {
		lbl := strings.TrimSpace(raw)
		if lbl == "" || strings.EqualFold(lbl, `\All`) {
			continue
		}
		return true
	}
	return false
}

// ShouldIncludeGmailSourceMessage evaluates the target-independent Gmail
// source rule for one message read from a folder with canonical role
// folderRole. It is shared by mailbox migrations and exports:
//   - "All Mail" (\All) contributes only messages without any other label.
//   - Every other folder contributes all of its messages.
func ShouldIncludeGmailSourceMessage(folderRole string, msg MailMessage) bool {
	if folderRole == MailRoleAll {
		return !GmailMessageHasOtherLabels(msg.Labels)
	}
	return true
}

// FilterGmailSourceMessages filters messages read from a Gmail folder using
// the target-independent source rules.
func FilterGmailSourceMessages(folderRole string, msgs []MailMessage) []MailMessage {
	if folderRole != MailRoleAll || len(msgs) == 0 {
		return msgs
	}
	out := make([]MailMessage, 0, len(msgs))
	for _, msg := range msgs {
		if ShouldIncludeGmailSourceMessage(folderRole, msg) {
			out = append(out, msg)
		}
	}
	return out
}

// ResolveMailTargetFolderWithRole resolves the destination folder path for a
// source folder taking its canonical role into account. For non-Gmail targets,
// an unmapped "All Mail" folder defaults to "/Archive".
func ResolveMailTargetFolderWithRole(sourceFolder, folderRole string, mapping map[string]string, targetIsGmail bool) string {
	norm := NormalizeMailFolderPath(sourceFolder)
	if len(mapping) > 0 {
		if mapped, ok := mapping[norm]; ok && strings.TrimSpace(mapped) != "" {
			return NormalizeMailFolderPath(mapped)
		}
		trimmed := strings.Trim(norm, "/")
		if mapped, ok := mapping[trimmed]; ok && strings.TrimSpace(mapped) != "" {
			return NormalizeMailFolderPath(mapped)
		}
	}
	if folderRole == MailRoleAll && !targetIsGmail {
		return "/Archive"
	}
	return ResolveMailTargetFolder(norm, mapping)
}

// GmailLabelForFolder returns the Gmail X-GM-LABELS token corresponding to a
// folder path and its canonical role. "All Mail" returns "" because archived
// messages in All Mail carry no label of their own.
func GmailLabelForFolder(folderPath, folderRole string) string {
	role := folderRole
	if role == "" {
		role = DetectMailFolderRole(folderPath, "")
	}
	switch role {
	case MailRoleAll:
		return ""
	case MailRoleInbox:
		return `\Inbox`
	case MailRoleSent:
		return `\Sent`
	case MailRoleDrafts:
		return `\Draft`
	case MailRoleFlagged:
		return `\Starred`
	case MailRoleImportant:
		return `\Important`
	case MailRoleJunk:
		return `\Junk`
	case MailRoleTrash:
		return `\Trash`
	default:
		return strings.Trim(NormalizeMailFolderPath(folderPath), "/")
	}
}

// MissingGmailLabels returns the subset of desired labels not already present
// in existing (ignoring empty entries and \All). System labels starting with
// '\' are compared case-insensitively; user labels are compared exactly.
func MissingGmailLabels(desired, existing []string) []string {
	has := make(map[string]bool, len(existing))
	for _, raw := range existing {
		lbl := strings.TrimSpace(raw)
		if lbl == "" {
			continue
		}
		if strings.HasPrefix(lbl, `\`) {
			has[strings.ToLower(lbl)] = true
		} else {
			has[lbl] = true
		}
	}

	var missing []string
	seen := make(map[string]bool, len(desired))
	for _, raw := range desired {
		lbl := strings.TrimSpace(raw)
		if lbl == "" || strings.EqualFold(lbl, `\All`) {
			continue
		}
		key := lbl
		if strings.HasPrefix(lbl, `\`) {
			key = strings.ToLower(lbl)
		}
		if has[key] || seen[key] {
			continue
		}
		seen[key] = true
		missing = append(missing, lbl)
	}
	return missing
}
