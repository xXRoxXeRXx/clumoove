package restore

import (
	"context"
	"path"
	"slices"
	"strings"

	"backend/internal/db"
	"backend/internal/storage"
)

// gmailSystemLabel describes where messages with a Gmail system label belong.
type gmailSystemLabel struct {
	names []string
	role  string
	// gmailFolder and otherFolder are used if the target does not report a folder
	// with the role; subfolder is the name below a dated restore folder.
	gmailFolder, otherFolder, subfolder string
}

// gmailArchive is the place of messages without any label.
var gmailArchive = gmailSystemLabel{role: storage.MailRoleAll, gmailFolder: "/[Gmail]/All Mail", otherFolder: "/Archive", subfolder: "Archive"}

var gmailSystemLabels = []gmailSystemLabel{
	{[]string{`\inbox`}, storage.MailRoleInbox, "/INBOX", "/INBOX", "INBOX"},
	{[]string{`\sent`}, storage.MailRoleSent, "/[Gmail]/Sent Mail", "/Sent", "Sent"},
	{[]string{`\draft`, `\drafts`}, storage.MailRoleDrafts, "/[Gmail]/Drafts", "/Drafts", "Drafts"},
	{[]string{`\starred`, `\flagged`}, storage.MailRoleFlagged, "/[Gmail]/Starred", "/Starred", "Starred"},
	{[]string{`\important`}, storage.MailRoleImportant, "/[Gmail]/Important", "/Important", "Important"},
	{[]string{`\junk`}, storage.MailRoleJunk, "/[Gmail]/Spam", "/Junk", "Spam"},
	{[]string{`\trash`}, storage.MailRoleTrash, "/[Gmail]/Trash", "/Trash", "Trash"},
}

func findGmailSystemLabel(label string) (gmailSystemLabel, bool) {
	if label == "" {
		return gmailArchive, true
	}
	for _, system := range gmailSystemLabels {
		if slices.Contains(system.names, strings.ToLower(label)) {
			return system, true
		}
	}
	return gmailSystemLabel{}, false
}

// mailPlacement is one place in the target where a Gmail message belongs.
type mailPlacement struct {
	folder string
	// label stands for folder on a Gmail target. All Mail has none.
	label string
	role  string
}

// mailPlacementRules decide where the messages of a Gmail snapshot go. The
// preview, the planning and the transfer share them, so they always agree.
type mailPlacementRules struct {
	targetRoot string
	mapping    map[string]string
	selected   []string
	// roles are the special folders of the target. Without them, for example
	// during planning, the usual names apply.
	roles         map[string]string
	targetIsGmail bool
}

func (r mailPlacementRules) placements(itemPath string, meta db.MailSnapshotMetadata) []mailPlacement {
	folderOf := make(map[string]string, len(meta.FolderLabels))
	archiveFolder := ""
	for folder, label := range meta.FolderLabels {
		if label == "" {
			archiveFolder = folder
		} else {
			folderOf[gmailLabelKey(label)] = folder
		}
	}

	onlyFolders := r.selectsOnlyFolders(itemPath, meta)
	places := make([]mailPlacement, 0, len(meta.Labels))
	add := func(place mailPlacement) {
		if !slices.ContainsFunc(places, func(p mailPlacement) bool { return p.folder == place.folder }) {
			places = append(places, place)
		}
	}
	for _, label := range cleanGmailLabels(meta.Labels) {
		folder := folderOf[gmailLabelKey(label)]
		if onlyFolders && !r.selects(folder) {
			continue
		}
		add(r.place(label, folder))
	}
	if len(places) == 0 {
		add(r.place("", archiveFolder))
	}
	return places
}

// selectsOnlyFolders reports whether the user chose some of the folders of a
// message rather than the message itself, the whole snapshot, or All Mail.
func (r mailPlacementRules) selectsOnlyFolders(itemPath string, meta db.MailSnapshotMetadata) bool {
	if len(r.selected) == 0 || len(meta.FolderLabels) == 0 {
		return false
	}
	if slices.Contains(r.selected, "") || slices.Contains(r.selected, itemPath) {
		return false
	}
	for folder, label := range meta.FolderLabels {
		if label == "" && r.selects(folder) {
			return false
		}
	}
	return true
}

func (r mailPlacementRules) selects(folder string) bool {
	return folder != "" && slices.ContainsFunc(r.selected, func(selected string) bool {
		return folder == selected || strings.HasPrefix(folder, selected+"/")
	})
}

// place returns the place for one label that snapshotFolder showed. The folder is
// empty if the backup did not include it.
func (r mailPlacementRules) place(label, snapshotFolder string) mailPlacement {
	system, isSystem := findGmailSystemLabel(label)
	source := snapshotFolder
	if source == "" {
		source = strings.Trim(label, "/")
		if isSystem {
			source = strings.Trim(system.gmailFolder, "/")
		}
	}
	source = storage.NormalizeMailFolderPath(source)
	mapped := storage.ResolveMailTargetFolder(source, r.mapping)
	isMapped := mapped != source

	if root := strings.Trim(strings.TrimSpace(r.targetRoot), "/"); root != "" {
		name := strings.Trim(label, "/")
		switch {
		case isMapped && !(storage.IsGmailSystemFolder(mapped) && isSystem):
			name = strings.Trim(mapped, "/")
		case isSystem:
			name = system.subfolder
		}
		folder := storage.NormalizeMailFolderPath(root + "/" + name)
		return mailPlacement{folder: folder, label: strings.Trim(folder, "/")}
	}
	if isMapped {
		place := mailPlacement{folder: mapped}
		if r.targetIsGmail {
			place.label = storage.GmailLabelForMappedFolder(source, system.role, mapped)
			if target, ok := findGmailSystemLabel(place.label); ok {
				place.role = target.role
			}
		}
		return place
	}
	if !isSystem {
		return mailPlacement{folder: storage.NormalizeMailFolderPath(label), label: label}
	}
	place := mailPlacement{folder: system.otherFolder, label: label, role: system.role}
	role := system.role
	if r.targetIsGmail {
		place.folder = system.gmailFolder
	} else if role == storage.MailRoleAll {
		role = storage.MailRoleArchive
	}
	if folder := r.roles[role]; folder != "" && role != storage.MailRoleInbox {
		place.folder = folder
	}
	return place
}

// gmailStorePlan says how one message is stored once in a Gmail mailbox.
type gmailStorePlan struct {
	folder string
	role   string
	// labels are all labels the message gets, including the one of folder.
	labels []string
	// lookIn lists the folders that can already contain the message.
	lookIn []string
}

func (r mailPlacementRules) gmailPlan(itemPath string, meta db.MailSnapshotMetadata, allMailFolder string) gmailStorePlan {
	places := r.placements(itemPath, meta)
	plan := gmailStorePlan{}
	best := 0
	for _, place := range places {
		if place.label != "" {
			plan.labels = append(plan.labels, place.label)
		}
		if priority := storage.GmailFolderPriority(place.role); priority > best {
			best, plan.folder, plan.role = priority, place.folder, place.role
		}
	}
	// Starred and Important are only views, so the message goes to All Mail.
	if best <= storage.GmailFolderPriority(storage.MailRoleFlagged) {
		plan.folder, plan.role = allMailFolder, storage.MailRoleAll
	}
	plan.lookIn = []string{plan.folder}
	// A dated folder gets its own copy, whatever the mailbox already contains.
	if strings.Trim(r.targetRoot, "/ ") == "" && plan.folder != allMailFolder {
		plan.lookIn = []string{allMailFolder, plan.folder}
	}
	return plan
}

func gmailLabelKey(label string) string {
	label = strings.TrimSpace(label)
	if strings.HasPrefix(label, `\`) {
		return strings.ToLower(label)
	}
	return label
}

func cleanGmailLabels(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, r := range raw {
		label := strings.TrimSpace(r)
		key := gmailLabelKey(label)
		if label == "" || key == `\all` || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, label)
	}
	return out
}

// discoverTargetFoldersByRole lists the special folders of the target. An error is
// returned, because the usual names would create wrong folders in a mailbox that
// uses another language.
func discoverTargetFoldersByRole(ctx context.Context, target any) (map[string]string, error) {
	byRole := make(map[string]string)
	lister, ok := target.(storage.MailFolderLister)
	if !ok {
		return byRole, nil
	}
	folders, err := lister.ListMailFolders(ctx)
	if err != nil {
		return nil, err
	}
	for _, f := range folders {
		if f.NoSelect {
			continue
		}
		norm := storage.NormalizeMailFolderPath(f.Path)
		role := f.Role
		if role == "" {
			role = storage.DetectMailFolderRole(norm, f.SpecialUse)
		}
		if role != "" && byRole[role] == "" {
			byRole[role] = norm
		}
	}
	return byRole, nil
}

// gmailLabelTarget returns the label operations of target, or nil if it is not a
// Gmail mailbox.
func gmailLabelTarget(ctx context.Context, target any) (storage.MailLabelTarget, error) {
	labels, ok := target.(storage.MailLabelTarget)
	if !ok {
		return nil, nil
	}
	if supported, err := labels.SupportsGmailLabels(ctx); err != nil || !supported {
		return nil, err
	}
	return labels, nil
}

// targetFolderOf returns the folder that contains the planned path of a message.
func targetFolderOf(targetPath string) string {
	folder := path.Dir(targetPath)
	if folder == "." || folder == "" {
		return "/INBOX"
	}
	return folder
}
