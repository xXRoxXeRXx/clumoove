package storage

import (
	"context"
	"errors"
	"sort"
	"strings"
)

// Canonical special mail folder roles recognised via RFC 6154 SPECIAL-USE
// attributes or known English/German folder names.
const (
	MailRoleInbox     = "inbox"
	MailRoleSent      = "sent"
	MailRoleDrafts    = "drafts"
	MailRoleArchive   = "archive"
	MailRoleJunk      = "junk"
	MailRoleTrash     = "trash"
	MailRoleAll       = "all"
	MailRoleFlagged   = "flagged"
	MailRoleImportant = "important"
)

// MailFolder describes one IMAP folder discovered on a mailbox.
type MailFolder struct {
	Path        string `json:"path"`
	Name        string `json:"name"`
	Mailbox     string `json:"mailbox"`
	Delimiter   string `json:"delimiter,omitempty"`
	SpecialUse  string `json:"special_use,omitempty"`
	Role        string `json:"role,omitempty"`
	NoSelect    bool   `json:"no_select,omitempty"`
	HasChildren bool   `json:"has_children,omitempty"`
}

// MailFolderLister is an optional capability implemented by mailbox providers
// that can return a flat list of all folders with their special-use roles.
type MailFolderLister interface {
	ListMailFolders(ctx context.Context) ([]MailFolder, error)
}

// MailFolderSizer is an optional capability of mailbox providers that can tell
// the total message size of folders, for example to estimate how long a job
// takes under a daily provider limit.
type MailFolderSizer interface {
	MailFolderSizes(ctx context.Context, folderPaths []string) (map[string]int64, error)
}

// knownMailFolderRoleNames maps lowercased English and German folder base names
// to canonical mail roles when the server does not advertise RFC 6154 roles.
var knownMailFolderRoleNames = map[string]string{
	// Sent
	"sent":                  MailRoleSent,
	"sent items":            MailRoleSent,
	"sent messages":         MailRoleSent,
	"sent mail":             MailRoleSent,
	"gesendet":              MailRoleSent,
	"gesendete":             MailRoleSent,
	"gesendete objekte":     MailRoleSent,
	"gesendete elemente":    MailRoleSent,
	"gesendete nachrichten": MailRoleSent,
	"postausgang":           MailRoleSent,

	// Drafts
	"draft":     MailRoleDrafts,
	"drafts":    MailRoleDrafts,
	"entwurf":   MailRoleDrafts,
	"entwürfe":  MailRoleDrafts,
	"entwuerfe": MailRoleDrafts,

	// Archive
	"archive":  MailRoleArchive,
	"archives": MailRoleArchive,
	"archiv":   MailRoleArchive,

	// Junk / Spam
	"junk":         MailRoleJunk,
	"junk e-mail":  MailRoleJunk,
	"junk email":   MailRoleJunk,
	"junk-e-mail":  MailRoleJunk,
	"spam":         MailRoleJunk,
	"bulk mail":    MailRoleJunk,
	"bulk":         MailRoleJunk,
	"unerwünscht":  MailRoleJunk,
	"unerwuenscht": MailRoleJunk,
	"werbung":      MailRoleJunk,
	"spamverdacht": MailRoleJunk,

	// Trash
	"trash":               MailRoleTrash,
	"deleted":             MailRoleTrash,
	"deleted items":       MailRoleTrash,
	"deleted messages":    MailRoleTrash,
	"bin":                 MailRoleTrash,
	"papierkorb":          MailRoleTrash,
	"gelöscht":            MailRoleTrash,
	"geloescht":           MailRoleTrash,
	"gelöschte elemente":  MailRoleTrash,
	"geloeschte elemente": MailRoleTrash,
	"gelöschte objekte":   MailRoleTrash,
	"geloeschte objekte":  MailRoleTrash,

	// Gmail virtual / system folders
	"all mail":         MailRoleAll,
	"alle nachrichten": MailRoleAll,
	"starred":          MailRoleFlagged,
	"markiert":         MailRoleFlagged,
	"important":        MailRoleImportant,
	"wichtig":          MailRoleImportant,
}

// DetectMailFolderRole returns the canonical special folder role for a folder.
// Server-declared RFC 6154 roles (specialUse) always take precedence over
// name-based detection. Names only count where servers keep special folders: at
// the top level, directly below the inbox, or below Gmail's system folder. A
// deeper folder such as /Clients/Acme/Sent is an ordinary one.
func DetectMailFolderRole(folderPath, specialUse string) string {
	switch strings.ToLower(strings.TrimSpace(specialUse)) {
	case MailRoleSent, `\sent`:
		return MailRoleSent
	case MailRoleDrafts, `\drafts`:
		return MailRoleDrafts
	case MailRoleArchive, `\archive`:
		return MailRoleArchive
	case MailRoleJunk, `\junk`:
		return MailRoleJunk
	case MailRoleTrash, `\trash`:
		return MailRoleTrash
	case MailRoleAll, `\all`:
		return MailRoleAll
	case MailRoleFlagged, `\flagged`:
		return MailRoleFlagged
	case MailRoleImportant, `\important`:
		return MailRoleImportant
	}

	trimmed := strings.Trim(strings.TrimSpace(folderPath), "/")
	if trimmed == "" {
		return ""
	}
	if strings.EqualFold(trimmed, "INBOX") {
		return MailRoleInbox
	}

	leaf := trimmed
	if parent, child, nested := strings.Cut(trimmed, "/"); nested {
		switch strings.ToLower(parent) {
		case "inbox", "[gmail]", "[google mail]":
			leaf = child
		default:
			return ""
		}
	}
	if role, ok := knownMailFolderRoleNames[strings.ToLower(strings.TrimSpace(leaf))]; ok {
		return role
	}
	return ""
}

// IsDefaultExcludedMailRole reports whether a mail folder role should be
// deselected by default in migrations (spam and trash).
func IsDefaultExcludedMailRole(role string) bool {
	return role == MailRoleJunk || role == MailRoleTrash
}

// NormalizeMailFolderPath canonicalizes a slash-delimited mail folder path.
func NormalizeMailFolderPath(raw string) string {
	trimmed := strings.Trim(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "/"
	}
	parts := strings.Split(trimmed, "/")
	cleaned := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			cleaned = append(cleaned, p)
		}
	}
	if len(cleaned) == 0 {
		return "/"
	}
	return "/" + strings.Join(cleaned, "/")
}

// ValidateMailFolderPath checks that a user-supplied mail folder path is
// non-empty, non-root, and free of traversal or control characters.
func ValidateMailFolderPath(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("mail folder path is empty")
	}
	if err := validateStoragePath(trimmed); err != nil {
		return err
	}
	norm := NormalizeMailFolderPath(trimmed)
	if norm == "/" {
		return errors.New("mail folder path must not be root")
	}
	for _, seg := range strings.Split(strings.Trim(norm, "/"), "/") {
		if seg == "." || seg == ".." {
			return errors.New("mail folder path contains invalid segment")
		}
	}
	return nil
}

// NormalizeMailFolderMapping validates and normalizes every source and target
// folder path in mapping. It returns nil, nil when mapping is empty.
func NormalizeMailFolderMapping(mapping map[string]string) (map[string]string, error) {
	if len(mapping) == 0 {
		return nil, nil
	}
	normalized := make(map[string]string, len(mapping))
	for src, tgt := range mapping {
		if err := ValidateMailFolderPath(src); err != nil {
			return nil, err
		}
		if err := ValidateMailFolderPath(tgt); err != nil {
			return nil, err
		}
		normalized[NormalizeMailFolderPath(src)] = NormalizeMailFolderPath(tgt)
	}
	return normalized, nil
}

// BuildDefaultMailFolderMapping computes the default source->target folder
// mapping and default-selected source folders (excluding spam, trash, and
// non-selectable container folders).
func BuildDefaultMailFolderMapping(sourceFolders, targetFolders []MailFolder) (map[string]string, []string) {
	// Index target folders by role, preferring explicit RFC 6154 SPECIAL-USE
	// declarations over name-matched folders.
	targetByRole := make(map[string]MailFolder)
	for _, tf := range targetFolders {
		if tf.NoSelect {
			continue
		}
		role := tf.Role
		if role == "" {
			role = DetectMailFolderRole(tf.Path, tf.SpecialUse)
		}
		if role == "" {
			continue
		}
		existing, exists := targetByRole[role]
		if !exists || (existing.SpecialUse == "" && tf.SpecialUse != "") {
			tf.Path = NormalizeMailFolderPath(tf.Path)
			targetByRole[role] = tf
		}
	}

	// Sort source folders shallow-first so parent mappings exist before children.
	sortedSource := make([]MailFolder, len(sourceFolders))
	copy(sortedSource, sourceFolders)
	sort.SliceStable(sortedSource, func(i, j int) bool {
		di := strings.Count(NormalizeMailFolderPath(sortedSource[i].Path), "/")
		dj := strings.Count(NormalizeMailFolderPath(sortedSource[j].Path), "/")
		if di != dj {
			return di < dj
		}
		return strings.ToLower(sortedSource[i].Path) < strings.ToLower(sortedSource[j].Path)
	})

	mapping := make(map[string]string)
	defaultSelected := make([]string, 0, len(sortedSource))

	for _, sf := range sortedSource {
		if sf.NoSelect {
			continue
		}
		srcPath := NormalizeMailFolderPath(sf.Path)
		if srcPath == "/" {
			continue
		}
		role := sf.Role
		if role == "" {
			role = DetectMailFolderRole(srcPath, sf.SpecialUse)
		}

		targetPath := srcPath
		if role != "" {
			if tf, ok := targetByRole[role]; ok {
				targetPath = tf.Path
			} else if role == MailRoleAll {
				// Gmail "All Mail" contributes only label-less messages, which
				// go to the target's archive folder (creating /Archive if none exists).
				if arch, hasArch := targetByRole[MailRoleArchive]; hasArch {
					targetPath = arch.Path
				} else {
					targetPath = "/Archive"
				}
			} else if role == MailRoleInbox {
				targetPath = "/INBOX"
			}
		} else {
			// If a parent folder was mapped to a different path (e.g. a renamed
			// special folder), preserve nesting under that mapped parent.
			targetPath = resolveParentMappedPath(srcPath, mapping)
		}

		mapping[srcPath] = targetPath
		if !IsDefaultExcludedMailRole(role) {
			defaultSelected = append(defaultSelected, srcPath)
		}
	}

	return mapping, defaultSelected
}

func resolveParentMappedPath(srcPath string, mapping map[string]string) string {
	norm := NormalizeMailFolderPath(srcPath)
	if len(mapping) == 0 {
		return norm
	}
	parts := strings.Split(strings.Trim(norm, "/"), "/")
	for i := len(parts) - 1; i >= 1; i-- {
		prefix := "/" + strings.Join(parts[:i], "/")
		if mappedPrefix, ok := mapping[prefix]; ok && mappedPrefix != "" {
			mappedNorm := NormalizeMailFolderPath(mappedPrefix)
			suffix := strings.Join(parts[i:], "/")
			if mappedNorm == "/" {
				return "/" + suffix
			}
			return mappedNorm + "/" + suffix
		}
	}
	return norm
}

// ResolveMailTargetFolder resolves the destination folder path for sourceFolder
// using mapping. Exact matches take priority, followed by the longest matching
// ancestor prefix; unmapped folders keep their normalized path.
func ResolveMailTargetFolder(sourceFolder string, mapping map[string]string) string {
	norm := NormalizeMailFolderPath(sourceFolder)
	if len(mapping) == 0 {
		return norm
	}
	if mapped, ok := mapping[norm]; ok && strings.TrimSpace(mapped) != "" {
		return NormalizeMailFolderPath(mapped)
	}
	// Also check unnormalized keys in case callers passed "Sent" instead of "/Sent".
	trimmed := strings.Trim(norm, "/")
	if mapped, ok := mapping[trimmed]; ok && strings.TrimSpace(mapped) != "" {
		return NormalizeMailFolderPath(mapped)
	}
	return resolveParentMappedPath(norm, mapping)
}
