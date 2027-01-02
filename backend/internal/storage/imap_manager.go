package storage

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

var (
	_ ManagerConnector    = (*IMAPProvider)(nil)
	_ ManagerLister       = (*IMAPProvider)(nil)
	_ ManagerDownloader   = (*IMAPProvider)(nil)
	_ ManagerPathResolver = (*IMAPProvider)(nil)
)

const (
	mailManagerFolderPrefix  = "dir:"
	mailManagerMessagePrefix = "msg:"
	mailManagerMaxNameRunes  = 120
	mailManagerMIMEType      = "message/rfc822"
)

// ConnectManager verifies the mailbox sign-in for the read-only file manager.
func (p *IMAPProvider) ConnectManager(ctx context.Context) (bool, error) {
	return p.Connect(ctx)
}

// ListManager lists the sub-folders and then the messages (newest first) of one
// mail folder. The cursor is the number of entries already returned. Messages
// are read-only: nothing is marked as read or changed on the server.
func (p *IMAPProvider) ListManager(ctx context.Context, locator ManagerLocator, options ManagerListOptions) (ManagerPage, error) {
	folder, err := mailManagerFolderPath(locator)
	if err != nil {
		return ManagerPage{}, err
	}
	limit := options.Limit
	if limit <= 0 {
		limit = defaultManagerPageSize
	}
	offset := 0
	if options.Cursor != "" {
		offset, err = strconv.Atoi(options.Cursor)
		if err != nil || offset < 0 {
			return ManagerPage{}, fmt.Errorf("mail manager list: invalid cursor: %w", ErrNotFound)
		}
	}

	children, err := p.GetDirectoryListing(ctx, "mails", folder)
	if err != nil {
		return ManagerPage{}, err
	}
	folders := make([]ManagerItem, 0, len(children))
	for _, child := range children {
		if !child.IsDir {
			continue
		}
		folders = append(folders, ManagerItem{
			Locator: ManagerLocator{Path: child.Path, NativeID: mailManagerFolderPrefix + child.Path},
			Name:    child.Name,
			IsDir:   true,
		})
	}
	sortManagerItems(folders)

	items := make([]ManagerItem, 0, limit)
	if offset < len(folders) {
		end := offset + limit
		if end > len(folders) {
			end = len(folders)
		}
		items = append(items, folders[offset:end]...)
	}

	totalMessages := 0
	selectable := folder != "/" && !p.mailManagerFolderNoSelect(ctx, folder)
	if selectable {
		remaining := limit - len(items)
		messageOffset := offset - len(folders)
		if messageOffset < 0 {
			messageOffset = 0
		}
		messages, total, err := p.listMailMessagePage(ctx, folder, messageOffset, remaining)
		if err != nil {
			return ManagerPage{}, err
		}
		totalMessages = total
		for _, msg := range messages {
			items = append(items, mailManagerItem(folder, msg))
		}
	}

	page := ManagerPage{Items: items, PaginationMode: "native"}
	if next := offset + len(items); len(items) > 0 && next < len(folders)+totalMessages {
		page.NextCursor = strconv.Itoa(next)
	}
	return page, nil
}

// ResolveManagerPath maps a folder path to a manager locator with breadcrumbs.
func (p *IMAPProvider) ResolveManagerPath(_ context.Context, value string) (ManagerLocator, []ManagerBreadcrumb, bool, error) {
	if err := validateStoragePath(value); err != nil {
		return ManagerLocator{}, nil, false, err
	}
	folder := CanonicalManagerPath(value)
	if folder == "/" {
		return ManagerLocator{Path: "/"}, nil, false, nil
	}
	segments := strings.Split(strings.TrimPrefix(folder, "/"), "/")
	breadcrumbs := make([]ManagerBreadcrumb, 0, len(segments))
	current := ""
	for _, segment := range segments {
		current += "/" + segment
		breadcrumbs = append(breadcrumbs, ManagerBreadcrumb{
			Name:    segment,
			Locator: ManagerLocator{Path: current, NativeID: mailManagerFolderPrefix + current},
		})
	}
	return breadcrumbs[len(breadcrumbs)-1].Locator, breadcrumbs, false, nil
}

// DownloadManager streams one message as an .eml file without changing its flags.
func (p *IMAPProvider) DownloadManager(ctx context.Context, locator ManagerLocator) (ManagerDownload, error) {
	folder, uidValidity, uid, err := parseMailManagerMessageID(locator.NativeID)
	if err != nil {
		return ManagerDownload{}, err
	}
	mailbox, err := p.mailManagerMailbox(ctx, folder)
	if err != nil {
		return ManagerDownload{}, err
	}
	stream, err := p.StreamMailMessage(ctx, mailbox, uidValidity, uid)
	if err != nil {
		return ManagerDownload{}, err
	}
	name := path.Base(locator.Path)
	if name == "" || name == "/" || name == "." {
		name = fmt.Sprintf("%d.eml", uid)
	}
	return ManagerDownload{
		Item: ManagerItem{
			Locator:  locator,
			Name:     name,
			Size:     MailStreamSize(stream, 0),
			MIMEType: mailManagerMIMEType,
		},
		Stream: stream,
	}, nil
}

func (p *IMAPProvider) mailManagerMailbox(ctx context.Context, folder string) (_ string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.beginLocked(ctx)()
	defer func() { err = imapOperationError(ctx, err) }()
	if err := p.ensureConnectedLocked(ctx); err != nil {
		return "", err
	}
	return p.resolveMailboxNameLocked(folder), nil
}

// mailManagerFolderNoSelect reports whether folder is a pure container that
// holds sub-folders but no messages.
func (p *IMAPProvider) mailManagerFolderNoSelect(ctx context.Context, folder string) bool {
	siblings, err := p.GetDirectoryListing(ctx, "mails", path.Dir(folder))
	if err != nil {
		return false
	}
	for _, sibling := range siblings {
		if sibling.Path == folder {
			return sibling.Metadata.CustomProps["imap_noselect"] == "true"
		}
	}
	return false
}

// listMailMessagePage returns up to limit messages of a folder, newest first,
// starting at offset, plus the folder's total message count.
func (p *IMAPProvider) listMailMessagePage(ctx context.Context, folder string, offset, limit int) (_ []MailMessage, _ int, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.beginLocked(ctx)()
	defer func() { err = imapOperationError(ctx, err) }()

	if err := p.ensureConnectedLocked(ctx); err != nil {
		return nil, 0, err
	}
	mbName := p.resolveMailboxNameLocked(folder)
	selData, err := p.client.Select(mbName, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		if classified := p.classifyIMAPErrorLocked(err); classified != nil {
			return nil, 0, classified
		}
		return nil, 0, fmt.Errorf("imap examine folder failed: %w", ErrNotFound)
	}
	if selData.NumMessages == 0 {
		return nil, 0, nil
	}

	var all imap.UIDSet
	all.AddRange(1, 0) // 1:*
	uidData, err := p.client.Fetch(all, &imap.FetchOptions{UID: true}).Collect()
	if err != nil {
		if classified := p.classifyIMAPErrorLocked(err); classified != nil {
			return nil, 0, classified
		}
		return nil, 0, fmt.Errorf("imap list messages failed: %w", err)
	}
	uids := make([]imap.UID, 0, len(uidData))
	for _, msg := range uidData {
		uids = append(uids, msg.UID)
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] > uids[j] })
	total := len(uids)
	if offset >= total || limit <= 0 {
		return nil, total, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	var pageSet imap.UIDSet
	for _, uid := range uids[offset:end] {
		pageSet.AddNum(uid)
	}

	buffers, err := collectMailHeaders(p.client.Fetch(pageSet, &imap.FetchOptions{
		UID:          true,
		InternalDate: true,
		RFC822Size:   true,
		BodySection: []*imap.FetchItemBodySection{{
			Specifier:    imap.PartSpecifierHeader,
			HeaderFields: []string{"Message-ID", "Date", "From", "Subject"},
			Peek:         true,
		}},
	}))
	if err != nil {
		if classified := p.classifyIMAPErrorLocked(err); classified != nil {
			return nil, 0, classified
		}
		return nil, 0, fmt.Errorf("imap fetch headers failed: %w", err)
	}
	return mailManagerMessages(folder, mbName, selData.UIDValidity, buffers), total, nil
}

func mailManagerMessages(folder, mailbox string, uidValidity uint32, buffers []*imapclient.FetchMessageBuffer) []MailMessage {
	out := make([]MailMessage, 0, len(buffers))
	for _, buf := range buffers {
		var header []byte
		for _, section := range buf.BodySection {
			if len(section.Bytes) > 0 {
				header = section.Bytes
				break
			}
		}
		messageID, date, from, subject := ParseMailHeaders(header)
		out = append(out, MailMessage{
			Folder:       folder,
			Mailbox:      mailbox,
			UIDValidity:  uidValidity,
			UID:          uint32(buf.UID),
			Size:         buf.RFC822Size,
			InternalDate: buf.InternalDate,
			MessageID:    messageID,
			Date:         date,
			From:         from,
			Subject:      subject,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UID > out[j].UID })
	return out
}

func mailManagerItem(folder string, msg MailMessage) ManagerItem {
	name := mailManagerMessageName(msg)
	return ManagerItem{
		Locator: ManagerLocator{
			Path:     strings.TrimRight(folder, "/") + "/" + strconv.FormatUint(uint64(msg.UID), 10) + ".eml",
			NativeID: fmt.Sprintf("%s%d:%d:%s", mailManagerMessagePrefix, msg.UIDValidity, msg.UID, folder),
		},
		Name:     name,
		Size:     msg.Size,
		Modified: msg.InternalDate,
		MIMEType: mailManagerMIMEType,
	}
}

// mailManagerMessageName builds a readable single-segment file name from the
// subject; the message identity is always carried by the native ID.
func mailManagerMessageName(msg MailMessage) string {
	subject := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, msg.Subject)
	subject = strings.Join(strings.Fields(subject), " ")
	if subject == "" {
		subject = strconv.FormatUint(uint64(msg.UID), 10)
	}
	if runes := []rune(subject); len(runes) > mailManagerMaxNameRunes {
		subject = string(runes[:mailManagerMaxNameRunes])
	}
	return subject + ".eml"
}

func mailManagerFolderPath(locator ManagerLocator) (string, error) {
	if locator.NativeID != "" {
		folder, ok := strings.CutPrefix(locator.NativeID, mailManagerFolderPrefix)
		if !ok {
			return "", fmt.Errorf("mail manager list: %w", ErrNotFound)
		}
		if err := validateStoragePath(folder); err != nil {
			return "", err
		}
		return CanonicalManagerPath(folder), nil
	}
	if err := validateStoragePath(locator.Path); err != nil {
		return "", err
	}
	return CanonicalManagerPath(locator.Path), nil
}

func parseMailManagerMessageID(nativeID string) (folder string, uidValidity, uid uint32, err error) {
	rest, ok := strings.CutPrefix(nativeID, mailManagerMessagePrefix)
	if !ok {
		return "", 0, 0, fmt.Errorf("mail manager download: %w", ErrNotFound)
	}
	parts := strings.SplitN(rest, ":", 3)
	if len(parts) != 3 {
		return "", 0, 0, fmt.Errorf("mail manager download: %w", ErrNotFound)
	}
	validity, validityErr := strconv.ParseUint(parts[0], 10, 32)
	messageUID, uidErr := strconv.ParseUint(parts[1], 10, 32)
	if validityErr != nil || uidErr != nil || messageUID == 0 {
		return "", 0, 0, fmt.Errorf("mail manager download: %w", ErrNotFound)
	}
	if err := validateStoragePath(parts[2]); err != nil {
		return "", 0, 0, err
	}
	return CanonicalManagerPath(parts[2]), uint32(validity), uint32(messageUID), nil
}
