package storage

import (
	"strings"
)

// graphSkipKind classifies Microsoft Graph drive items (OneDrive for Business
// and SharePoint document libraries) that must not be transferred.
// Personal Vault is tracked separately via onedrive_special_folder="vault" so
// existing Personal Vault behavior stays intact.
func graphSkipKind(item oneDriveItem, parentPath string) string {
	if isOneNotePackage(item) {
		return graphNonTransferableOneNote
	}
	if item.Folder != nil {
		if (parentPath == "" || parentPath == "/") && strings.EqualFold(item.Name, "Forms") {
			return graphNonTransferableFormsFolder
		}
		if isGraphVersionControlFolder(item.Name) {
			return graphNonTransferableVersionControl
		}
		return ""
	}
	if item.Package == nil && isGraphOfficeLockFile(item.Name) {
		return graphNonTransferableOfficeLock
	}
	return ""
}

func isOneNotePackage(item oneDriveItem) bool {
	return item.Package != nil && strings.EqualFold(strings.TrimSpace(item.Package.Type), "oneNote")
}

func isGraphVersionControlFolder(name string) bool {
	return len(name) > len("_vti_") && strings.HasPrefix(strings.ToLower(name), "_vti_")
}

func isGraphOfficeLockFile(name string) bool {
	return len(name) > len("~$") && strings.HasPrefix(name, "~$")
}

// graphPathSkipReason checks whether a clean file path belongs to a
// path-identifiable Microsoft Graph skipped category (inside root /Forms,
// inside any _vti_* version-control folder, or a ~$* Office lock file).
// Used as defense-in-depth on direct file download paths without extra Graph
// round-trips.
func graphPathSkipReason(cleanPath string) (string, bool) {
	trimmed := strings.Trim(cleanPath, "/")
	if trimmed == "" {
		return "", false
	}
	segments := strings.Split(trimmed, "/")
	if len(segments) > 1 && strings.EqualFold(segments[0], "Forms") {
		return graphSkipReasonForKind(graphNonTransferableFormsFolder)
	}
	for _, dir := range segments[:len(segments)-1] {
		if isGraphVersionControlFolder(dir) {
			return graphSkipReasonForKind(graphNonTransferableVersionControl)
		}
	}
	if isGraphOfficeLockFile(segments[len(segments)-1]) {
		return graphSkipReasonForKind(graphNonTransferableOfficeLock)
	}
	return "", false
}

func graphSkipReasonForKind(kind string) (string, bool) {
	switch kind {
	case graphNonTransferableFormsFolder:
		return "SharePoint/OneDrive reserved Forms folder is skipped", true
	case graphNonTransferableVersionControl:
		return "SharePoint version-control system folder (_vti_*) is skipped", true
	case graphNonTransferableOfficeLock:
		return "Temporary Microsoft Office lock file (~$*) is skipped", true
	case graphNonTransferableOneNote:
		return "OneNote notebook package cannot be migrated through the API", true
	default:
		return "", false
	}
}
