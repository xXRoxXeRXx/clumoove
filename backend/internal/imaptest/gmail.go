package imaptest

import (
	"fmt"
	"strings"
)

type updatedGmailLabelMsg struct {
	seqNum int
	uid    uint32
	labels []string
}

func (s *Server) hasDisallowedGmailLabel(labels []string) bool {
	if len(s.opts.DisallowedGmailLabels) == 0 {
		return false
	}
	for _, lbl := range labels {
		for _, disallowed := range s.opts.DisallowedGmailLabels {
			if strings.EqualFold(lbl, disallowed) {
				return true
			}
		}
	}
	return false
}

func containsGmailLabel(labels []string, target string) bool {
	for _, l := range labels {
		if strings.HasPrefix(target, `\`) {
			if strings.EqualFold(l, target) {
				return true
			}
		} else if l == target {
			return true
		}
	}
	return false
}

func removeGmailLabel(labels []string, target string) []string {
	out := make([]string, 0, len(labels))
	for _, l := range labels {
		if strings.HasPrefix(target, `\`) {
			if strings.EqualFold(l, target) {
				continue
			}
		} else if l == target {
			continue
		}
		out = append(out, l)
	}
	return out
}

func gmailMailboxHasAttr(mb Mailbox, attr string) bool {
	for _, a := range mb.Attrs {
		if strings.EqualFold(a, attr) {
			return true
		}
	}
	return false
}

func gmailLabelForMailbox(mb Mailbox) string {
	if strings.EqualFold(mb.Name, "INBOX") {
		return `\Inbox`
	}
	if gmailMailboxHasAttr(mb, `\All`) {
		return ""
	}
	if gmailMailboxHasAttr(mb, `\Sent`) {
		return `\Sent`
	}
	if gmailMailboxHasAttr(mb, `\Drafts`) {
		return `\Draft`
	}
	if gmailMailboxHasAttr(mb, `\Flagged`) {
		return `\Starred`
	}
	if gmailMailboxHasAttr(mb, `\Important`) {
		return `\Important`
	}
	if gmailMailboxHasAttr(mb, `\Junk`) {
		return `\Junk`
	}
	if gmailMailboxHasAttr(mb, `\Trash`) {
		return `\Trash`
	}
	return mb.Name
}

func (s *Server) findAllMailIdxLocked() int {
	for i, mb := range s.mailboxes {
		if gmailMailboxHasAttr(mb, `\All`) {
			return i
		}
	}
	return -1
}

func (s *Server) findMailboxForGmailLabelLocked(label string, createUserLabel bool) int {
	if strings.EqualFold(label, `\Inbox`) {
		return s.findMailboxLocked("INBOX")
	}
	var wantAttr string
	switch strings.ToLower(label) {
	case `\sent`:
		wantAttr = `\Sent`
	case `\draft`, `\drafts`:
		wantAttr = `\Drafts`
	case `\starred`:
		wantAttr = `\Flagged`
	case `\important`:
		wantAttr = `\Important`
	case `\junk`:
		wantAttr = `\Junk`
	case `\trash`:
		wantAttr = `\Trash`
	}
	if wantAttr != "" {
		for i, mb := range s.mailboxes {
			if gmailMailboxHasAttr(mb, wantAttr) {
				return i
			}
		}
		return -1
	}
	if idx := s.findMailboxLocked(label); idx >= 0 {
		return idx
	}
	if !createUserLabel || strings.HasPrefix(label, `\`) || label == "" {
		return -1
	}
	delim := s.opts.DefaultDelimiter
	if delim == 0 {
		delim = '/'
	}
	uidVal := s.nextUIDValidity
	s.nextUIDValidity++
	s.mailboxes = append(s.mailboxes, Mailbox{
		Name:        label,
		Delimiter:   delim,
		UIDValidity: uidVal,
		NextUID:     1,
	})
	return len(s.mailboxes) - 1
}

func (s *Server) linkGmailMessageToAllMailLocked(srcIdx int, msg Message) {
	src := s.mailboxes[srcIdx]
	if gmailMailboxHasAttr(src, `\All`) || gmailMailboxHasAttr(src, `\Junk`) || gmailMailboxHasAttr(src, `\Trash`) {
		return
	}
	allIdx := s.findAllMailIdxLocked()
	if allIdx < 0 || allIdx == srcIdx {
		return
	}
	allMB := &s.mailboxes[allIdx]
	for i := range allMB.Messages {
		if allMB.Messages[i].GmailMsgID == msg.GmailMsgID && msg.GmailMsgID != 0 {
			allMB.Messages[i].Labels = append([]string(nil), msg.Labels...)
			return
		}
	}
	cp := msg
	cp.UID = allMB.NextUID
	allMB.NextUID++
	cp.Flags = append([]string(nil), msg.Flags...)
	cp.Labels = append([]string(nil), msg.Labels...)
	allMB.Messages = append(allMB.Messages, cp)
}

func (s *Server) applyGmailLabelsLocked(selectedMailbox, seqSet, upperItem string, labels []string) []updatedGmailLabelMsg {
	idx := s.findMailboxLocked(selectedMailbox)
	if idx < 0 {
		return nil
	}
	var updated []updatedGmailLabelMsg
	isAdd := strings.HasPrefix(upperItem, "+")
	isRemove := strings.HasPrefix(upperItem, "-")

	for i := range s.mailboxes[idx].Messages {
		msg := &s.mailboxes[idx].Messages[i]
		if !uidInSet(msg.UID, seqSet) {
			continue
		}
		switch {
		case isAdd:
			for _, l := range labels {
				if l != "" && !containsGmailLabel(msg.Labels, l) {
					msg.Labels = append(msg.Labels, l)
				}
			}
		case isRemove:
			for _, l := range labels {
				msg.Labels = removeGmailLabel(msg.Labels, l)
			}
		default:
			msg.Labels = append([]string(nil), labels...)
		}
		snapshot := *msg
		snapshot.Labels = append([]string(nil), msg.Labels...)
		snapshot.Flags = append([]string(nil), msg.Flags...)
		updated = append(updated, updatedGmailLabelMsg{
			seqNum: i + 1,
			uid:    msg.UID,
			labels: snapshot.Labels,
		})

		// Sync labels across all mailboxes holding this GmailMsgID, and ensure
		// the message is present in every mailbox matching its added labels.
		if snapshot.GmailMsgID != 0 {
			for mIdx := range s.mailboxes {
				for j := range s.mailboxes[mIdx].Messages {
					if s.mailboxes[mIdx].Messages[j].GmailMsgID == snapshot.GmailMsgID {
						s.mailboxes[mIdx].Messages[j].Labels = append([]string(nil), snapshot.Labels...)
					}
				}
			}
			if isAdd || !isRemove {
				for _, l := range snapshot.Labels {
					targetIdx := s.findMailboxForGmailLabelLocked(l, true)
					if targetIdx < 0 {
						continue
					}
					targetMB := &s.mailboxes[targetIdx]
					exists := false
					for j := range targetMB.Messages {
						if targetMB.Messages[j].GmailMsgID == snapshot.GmailMsgID {
							targetMB.Messages[j].Labels = append([]string(nil), snapshot.Labels...)
							exists = true
							break
						}
					}
					if !exists {
						cp := snapshot
						cp.UID = targetMB.NextUID
						targetMB.NextUID++
						targetMB.Messages = append(targetMB.Messages, cp)
					}
				}
			}
		}
	}
	return updated
}

func formatGmailLabels(labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	parts := make([]string, 0, len(labels))
	for _, lbl := range labels {
		if lbl == "" {
			continue
		}
		if strings.HasPrefix(lbl, `\`) {
			// Gmail system labels are written with a single leading backslash (unquoted).
			parts = append(parts, lbl)
		} else {
			parts = append(parts, quoteIMAPString(EncodeModifiedUTF7(lbl)))
		}
	}
	return strings.Join(parts, " ")
}

func parseGmailLabelList(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "(") {
		if !strings.HasSuffix(trimmed, ")") {
			return nil, fmt.Errorf("unterminated label list")
		}
		trimmed = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	}
	if trimmed == "" {
		return nil, nil
	}
	var out []string
	for i := 0; i < len(trimmed); {
		for i < len(trimmed) && trimmed[i] == ' ' {
			i++
		}
		if i >= len(trimmed) {
			break
		}
		if trimmed[i] == '"' {
			var b strings.Builder
			i++
			closed := false
			for i < len(trimmed) {
				if trimmed[i] == '\\' && i+1 < len(trimmed) {
					b.WriteByte(trimmed[i+1])
					i += 2
					continue
				}
				if trimmed[i] == '"' {
					i++
					closed = true
					break
				}
				b.WriteByte(trimmed[i])
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated quoted label")
			}
			val := b.String()
			if strings.HasPrefix(val, `\`) {
				out = append(out, val)
			} else {
				out = append(out, DecodeModifiedUTF7(val))
			}
			continue
		}
		start := i
		for i < len(trimmed) && trimmed[i] != ' ' {
			i++
		}
		atom := trimmed[start:i]
		if strings.HasPrefix(atom, `\`) {
			out = append(out, atom)
		} else {
			out = append(out, DecodeModifiedUTF7(atom))
		}
	}
	return out, nil
}

// SetGmailLabels replaces the Gmail labels on every copy of gmailMsgID,
// removing the message from label mailboxes it no longer carries and adding
// it to newly assigned label mailboxes (while keeping All Mail intact).
func (s *Server) SetGmailLabels(gmailMsgID uint64, labels []string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	var template *Message
	for i := range s.mailboxes {
		for j := range s.mailboxes[i].Messages {
			if s.mailboxes[i].Messages[j].GmailMsgID == gmailMsgID {
				cp := s.mailboxes[i].Messages[j]
				cp.Flags = append([]string(nil), cp.Flags...)
				cp.Labels = append([]string(nil), labels...)
				template = &cp
				break
			}
		}
		if template != nil {
			break
		}
	}
	if template == nil {
		return false
	}

	// Ensure target label mailboxes exist.
	for _, lbl := range labels {
		s.findMailboxForGmailLabelLocked(lbl, true)
	}

	// Update or remove copies in existing mailboxes.
	for i := range s.mailboxes {
		mb := &s.mailboxes[i]
		if gmailMailboxHasAttr(*mb, `\All`) {
			for j := range mb.Messages {
				if mb.Messages[j].GmailMsgID == gmailMsgID {
					mb.Messages[j].Labels = append([]string(nil), labels...)
				}
			}
			continue
		}
		mbLabel := gmailLabelForMailbox(*mb)
		shouldHave := mbLabel != "" && containsGmailLabel(labels, mbLabel)
		kept := mb.Messages[:0]
		found := false
		for _, m := range mb.Messages {
			if m.GmailMsgID != gmailMsgID {
				kept = append(kept, m)
				continue
			}
			if shouldHave {
				m.Labels = append([]string(nil), labels...)
				kept = append(kept, m)
				found = true
			}
		}
		mb.Messages = kept
		if shouldHave && !found {
			cp := *template
			cp.UID = mb.NextUID
			mb.NextUID++
			cp.Flags = append([]string(nil), template.Flags...)
			cp.Labels = append([]string(nil), labels...)
			mb.Messages = append(mb.Messages, cp)
		}
	}
	return true
}
