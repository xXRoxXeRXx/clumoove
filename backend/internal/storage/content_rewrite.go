package storage

import (
	"path"
	"strings"
)

// officeDocumentExtensions lists the Office formats into which SharePoint writes
// library metadata after an upload.
var officeDocumentExtensions = map[string]bool{
	".doc": true, ".docx": true, ".docm": true, ".dot": true, ".dotx": true, ".dotm": true,
	".xls": true, ".xlsx": true, ".xlsm": true, ".xlsb": true, ".xlt": true, ".xltx": true, ".xltm": true,
	".ppt": true, ".pptx": true, ".pptm": true, ".pot": true, ".potx": true, ".potm": true,
	".pps": true, ".ppsx": true, ".ppsm": true,
}

func isOfficeDocument(filePath string) bool {
	return officeDocumentExtensions[strings.ToLower(path.Ext(filePath))]
}

// TargetRewritesContent reports whether providerType may modify the stored bytes
// of targetPath after an upload. The size and hash of such a file legitimately
// differ from the source and must not fail a transfer.
func TargetRewritesContent(providerType, targetPath string) bool {
	entry, ok := defaultProviderCatalogue.lookup(providerType)
	return ok && entry.RewritesContent != nil && entry.RewritesContent(targetPath)
}

// ReservedTargetPath reports whether providerType treats targetPath as system
// content that its listings hide. Writing user data there would make it
// disappear from every later listing, which a sync reads as a deletion.
func ReservedTargetPath(providerType, targetPath string, isDir bool) (string, bool) {
	entry, ok := defaultProviderCatalogue.lookup(providerType)
	if !ok || entry.ReservedPath == nil {
		return "", false
	}
	return entry.ReservedPath(targetPath, isDir)
}

func sharePointReservedPath(targetPath string, isDir bool) (string, bool) {
	if isDir {
		// The path rules match the parents of a file.
		targetPath = strings.TrimSuffix(targetPath, "/") + "/child"
	}
	return graphPathSkipReason(targetPath, true)
}

// TargetSizeMatches reports whether a stored target size is acceptable for a
// source of sourceSize bytes. Files the provider may rewrite only need content
// when the source had any.
func TargetSizeMatches(providerType, targetPath string, targetSize, sourceSize int64) bool {
	if targetSize == sourceSize {
		return true
	}
	return targetSize > 0 && TargetRewritesContent(providerType, targetPath)
}
