package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const outlookDefaultContactsFolderID = "default"

type graphContactFolder struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
}

type graphEmailAddress struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

type graphPhysicalAddress struct {
	Street          string `json:"street"`
	City            string `json:"city"`
	State           string `json:"state"`
	CountryOrRegion string `json:"countryOrRegion"`
	PostalCode      string `json:"postalCode"`
}

func (a *graphPhysicalAddress) isEmpty() bool {
	if a == nil {
		return true
	}
	return strings.TrimSpace(a.Street) == "" &&
		strings.TrimSpace(a.City) == "" &&
		strings.TrimSpace(a.State) == "" &&
		strings.TrimSpace(a.PostalCode) == "" &&
		strings.TrimSpace(a.CountryOrRegion) == ""
}

// graphContact mirrors the Microsoft Graph v1.0 contact resource.
// Mapped fields are converted to RFC 2426 vCard 3.0; Outlook-specific fields
// with no standard vCard equivalent are explicitly detected, dropped, and
// recorded in the job log.
type graphContact struct {
	ID                   string                `json:"id"`
	ChangeKey            string                `json:"changeKey"`
	LastModifiedDateTime string                `json:"lastModifiedDateTime"`
	DisplayName          string                `json:"displayName"`
	GivenName            string                `json:"givenName"`
	MiddleName           string                `json:"middleName"`
	Surname              string                `json:"surname"`
	Title                string                `json:"title"`
	Generation           string                `json:"generation"`
	NickName             string                `json:"nickName"`
	EmailAddresses       []graphEmailAddress   `json:"emailAddresses"`
	MobilePhone          string                `json:"mobilePhone"`
	HomePhones           []string              `json:"homePhones"`
	BusinessPhones       []string              `json:"businessPhones"`
	HomeAddress          *graphPhysicalAddress `json:"homeAddress"`
	BusinessAddress      *graphPhysicalAddress `json:"businessAddress"`
	OtherAddress         *graphPhysicalAddress `json:"otherAddress"`
	CompanyName          string                `json:"companyName"`
	Department           string                `json:"department"`
	JobTitle             string                `json:"jobTitle"`
	PersonalNotes        string                `json:"personalNotes"`
	Birthday             string                `json:"birthday"`
	BusinessHomePage     string                `json:"businessHomePage"`
	Categories           []string              `json:"categories"`

	// Unmappable Outlook-specific properties (dropped and recorded in job log).
	IMAddresses     []string `json:"imAddresses"`
	Manager         string   `json:"manager"`
	AssistantName   string   `json:"assistantName"`
	SpouseName      string   `json:"spouseName"`
	Children        []string `json:"children"`
	OfficeLocation  string   `json:"officeLocation"`
	Profession      string   `json:"profession"`
	YomiGivenName   string   `json:"yomiGivenName"`
	YomiSurname     string   `json:"yomiSurname"`
	YomiCompanyName string   `json:"yomiCompanyName"`
	Initials        string   `json:"initials"`
	FileAs          string   `json:"fileAs"`
}

// graphMeBase returns the Microsoft Graph /v1.0/me root derived from the
// provider's pinned apiBase, scoping all Outlook requests strictly to the
// signed-in user's own mailbox.
func (p *OneDriveProvider) graphMeBase() string {
	if strings.HasSuffix(p.apiBase, "/me/drive") {
		return strings.TrimSuffix(p.apiBase, "/drive")
	}
	return strings.TrimRight(p.apiBase, "/") + "/me"
}

func (p *OneDriveProvider) listOutlookContacts(ctx context.Context, dirPath string) ([]CloudResource, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	clean, err := oneDrivePath(dirPath)
	if err != nil {
		return nil, err
	}
	if clean == "/" {
		return p.listOutlookContactFolders(ctx)
	}

	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	if len(parts) != 1 {
		return nil, ErrNotFound
	}
	folderID := parts[0]

	var nextURL string
	if folderID == outlookDefaultContactsFolderID {
		nextURL = p.graphMeBase() + "/contacts"
	} else {
		nextURL = p.graphMeBase() + "/contactFolders/" + url.PathEscape(folderID) + "/contacts"
	}

	var result []CloudResource
	for nextURL != "" {
		resp, err := p.doGraphRequest(ctx, graphRequestOptions{
			method:    http.MethodGet,
			url:       nextURL,
			authorize: true,
		})
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			return nil, oneDriveError("list contacts", resp.StatusCode)
		}
		var page struct {
			Value    []graphContact `json:"value"`
			NextLink string         `json:"@odata.nextLink"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if decodeErr != nil {
			return nil, fmt.Errorf("decode outlook contacts listing: %w", decodeErr)
		}
		for _, contact := range page.Value {
			if strings.TrimSpace(contact.ID) == "" {
				continue
			}
			result = append(result, outlookContactResource(folderID, contact))
		}
		if page.NextLink == "" {
			nextURL = ""
			continue
		}
		nextURL, err = p.validPaginationURL(page.NextLink)
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (p *OneDriveProvider) listOutlookContactFolders(ctx context.Context) ([]CloudResource, error) {
	nextURL := p.graphMeBase() + "/contactFolders?$select=id,displayName"
	var customFolders []CloudResource
	for nextURL != "" {
		resp, err := p.doGraphRequest(ctx, graphRequestOptions{
			method:    http.MethodGet,
			url:       nextURL,
			authorize: true,
		})
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			return nil, oneDriveError("list contact folders", resp.StatusCode)
		}
		var page struct {
			Value    []graphContactFolder `json:"value"`
			NextLink string               `json:"@odata.nextLink"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if decodeErr != nil {
			return nil, fmt.Errorf("decode outlook contact folders: %w", decodeErr)
		}
		for _, folder := range page.Value {
			id := strings.TrimSpace(folder.ID)
			if id == "" {
				continue
			}
			name := strings.TrimSpace(folder.DisplayName)
			if name == "" {
				name = id
			}
			customFolders = append(customFolders, CloudResource{
				Path:  "/" + id,
				Name:  name,
				IsDir: true,
			})
		}
		if page.NextLink == "" {
			nextURL = ""
			continue
		}
		nextURL, err = p.validPaginationURL(page.NextLink)
		if err != nil {
			return nil, err
		}
	}

	// Prepend the signed-in user's default Contacts folder after Graph confirms
	// Contacts.Read access on /v1.0/me/contactFolders.
	result := make([]CloudResource, 0, 1+len(customFolders))
	result = append(result, CloudResource{
		Path:  "/" + outlookDefaultContactsFolderID,
		Name:  "Contacts",
		IsDir: true,
	})
	result = append(result, customFolders...)
	return result, nil
}

func (p *OneDriveProvider) inspectOutlookContact(ctx context.Context, filePath string) (CloudResource, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	clean, err := oneDrivePath(filePath)
	if err != nil {
		return CloudResource{}, err
	}
	if clean == "/" {
		return CloudResource{Path: "/", IsDir: true}, nil
	}

	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	if len(parts) == 1 {
		folderID := parts[0]
		if folderID == outlookDefaultContactsFolderID {
			return CloudResource{Path: "/" + outlookDefaultContactsFolderID, Name: "Contacts", IsDir: true}, nil
		}
		resp, err := p.doGraphRequest(ctx, graphRequestOptions{
			method:    http.MethodGet,
			url:       p.graphMeBase() + "/contactFolders/" + url.PathEscape(folderID) + "?$select=id,displayName",
			authorize: true,
		})
		if err != nil {
			return CloudResource{}, err
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return CloudResource{}, oneDriveError("inspect contact folder", resp.StatusCode)
		}
		var folder graphContactFolder
		if err := json.NewDecoder(resp.Body).Decode(&folder); err != nil {
			return CloudResource{}, fmt.Errorf("decode outlook contact folder: %w", err)
		}
		name := strings.TrimSpace(folder.DisplayName)
		if name == "" {
			name = folderID
		}
		return CloudResource{Path: "/" + folderID, Name: name, IsDir: true}, nil
	}

	if len(parts) != 2 || !strings.HasSuffix(parts[1], ".vcf") {
		return CloudResource{}, ErrNotFound
	}
	folderID := parts[0]
	contactID := strings.TrimSuffix(parts[1], ".vcf")
	contact, err := p.fetchGraphContact(ctx, folderID, contactID)
	if err != nil {
		return CloudResource{}, err
	}
	return outlookContactResource(folderID, contact), nil
}

func (p *OneDriveProvider) downloadOutlookContact(ctx context.Context, filePath string) (io.ReadCloser, error) {
	clean, err := oneDrivePath(filePath)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	if len(parts) != 2 || !strings.HasSuffix(parts[1], ".vcf") {
		return nil, ErrNotFound
	}
	folderID := parts[0]
	contactID := strings.TrimSuffix(parts[1], ".vcf")

	contact, err := p.fetchGraphContact(ctx, folderID, contactID)
	if err != nil {
		return nil, err
	}
	vcf, dropped := formatGraphContactToVCF(contact)
	if len(dropped) > 0 {
		slog.WarnContext(ctx, "outlook_contact_properties_dropped",
			slog.String("component", "storage"),
			slog.String("provider", "onedrive"),
			slog.String("path", clean),
			slog.String("dropped_properties", strings.Join(dropped, ",")),
		)
	}
	return io.NopCloser(strings.NewReader(vcf)), nil
}

func (p *OneDriveProvider) fetchGraphContact(ctx context.Context, folderID, contactID string) (graphContact, error) {
	var endpoint string
	if folderID == outlookDefaultContactsFolderID {
		endpoint = p.graphMeBase() + "/contacts/" + url.PathEscape(contactID)
	} else {
		endpoint = p.graphMeBase() + "/contactFolders/" + url.PathEscape(folderID) + "/contacts/" + url.PathEscape(contactID)
	}
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method:    http.MethodGet,
		url:       endpoint,
		authorize: true,
	})
	if err != nil {
		return graphContact{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return graphContact{}, oneDriveError("fetch contact", resp.StatusCode)
	}
	var contact graphContact
	if err := json.NewDecoder(resp.Body).Decode(&contact); err != nil {
		return graphContact{}, fmt.Errorf("decode outlook contact: %w", err)
	}
	return contact, nil
}

func outlookContactResource(folderID string, contact graphContact) CloudResource {
	vcf, dropped := formatGraphContactToVCF(contact)
	modified, _ := time.Parse(time.RFC3339, contact.LastModifiedDateTime)
	var customProps map[string]string
	if len(dropped) > 0 {
		customProps = map[string]string{
			outlookDroppedPropertiesPropKey: strings.Join(dropped, ","),
		}
	}
	return CloudResource{
		Path:         "/" + folderID + "/" + contact.ID + ".vcf",
		Name:         graphContactDisplayName(contact) + ".vcf",
		Size:         int64(len(vcf)),
		IsDir:        false,
		ETag:         contact.ChangeKey,
		LastModified: modified,
		Metadata: FileMetadata{
			ModifiedTime: modified,
			CustomProps:  customProps,
		},
	}
}

func graphContactDisplayName(c graphContact) string {
	if name := strings.TrimSpace(c.DisplayName); name != "" {
		return name
	}
	combined := strings.TrimSpace(strings.TrimSpace(c.GivenName) + " " + strings.TrimSpace(c.Surname))
	if combined != "" {
		return combined
	}
	for _, em := range c.EmailAddresses {
		if addr := strings.TrimSpace(em.Address); addr != "" {
			return addr
		}
	}
	return "Unknown"
}

func escapeVCardValue(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "\r\n", "\\n")
	s = strings.ReplaceAll(s, "\n", "\\n")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, ";", "\\;")
	s = strings.ReplaceAll(s, ",", "\\,")
	return s
}

func escapeVCardURI(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "")
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, "\r", "")
	return strings.TrimSpace(s)
}

func hasNonEmptyString(values []string) bool {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// formatGraphContactToVCF converts a Microsoft Graph contact to RFC 2426 vCard
// 3.0 and returns the rendered vCard along with a deterministic list of
// Outlook-specific property names that could not be mapped and were dropped.
func formatGraphContactToVCF(c graphContact) (string, []string) {
	var sb strings.Builder
	sb.WriteString("BEGIN:VCARD\r\n")
	sb.WriteString("VERSION:3.0\r\n")

	if id := escapeVCardURI(c.ID); id != "" {
		sb.WriteString("UID:")
		sb.WriteString(id)
		sb.WriteString("\r\n")
	}

	// Names: FN (required by RFC 2426) and N (Family;Given;Additional;Prefixes;Suffixes).
	fn := graphContactDisplayName(c)
	sb.WriteString("FN:")
	sb.WriteString(escapeVCardValue(fn))
	sb.WriteString("\r\n")

	sb.WriteString(fmt.Sprintf("N:%s;%s;%s;%s;%s\r\n",
		escapeVCardValue(strings.TrimSpace(c.Surname)),
		escapeVCardValue(strings.TrimSpace(c.GivenName)),
		escapeVCardValue(strings.TrimSpace(c.MiddleName)),
		escapeVCardValue(strings.TrimSpace(c.Title)),
		escapeVCardValue(strings.TrimSpace(c.Generation)),
	))

	if nick := strings.TrimSpace(c.NickName); nick != "" {
		sb.WriteString("NICKNAME:")
		sb.WriteString(escapeVCardValue(nick))
		sb.WriteString("\r\n")
	}

	// Email addresses.
	for _, em := range c.EmailAddresses {
		addr := strings.TrimSpace(em.Address)
		if addr == "" {
			continue
		}
		sb.WriteString("EMAIL;TYPE=INTERNET:")
		sb.WriteString(escapeVCardValue(addr))
		sb.WriteString("\r\n")
	}

	// Phone numbers.
	if mobile := strings.TrimSpace(c.MobilePhone); mobile != "" {
		sb.WriteString("TEL;TYPE=CELL:")
		sb.WriteString(escapeVCardValue(mobile))
		sb.WriteString("\r\n")
	}
	for _, phone := range c.HomePhones {
		if trimmed := strings.TrimSpace(phone); trimmed != "" {
			sb.WriteString("TEL;TYPE=HOME,VOICE:")
			sb.WriteString(escapeVCardValue(trimmed))
			sb.WriteString("\r\n")
		}
	}
	for _, phone := range c.BusinessPhones {
		if trimmed := strings.TrimSpace(phone); trimmed != "" {
			sb.WriteString("TEL;TYPE=WORK,VOICE:")
			sb.WriteString(escapeVCardValue(trimmed))
			sb.WriteString("\r\n")
		}
	}

	// Postal addresses: PO Box;Extended;Street;City;Region;PostalCode;Country.
	writeADR := func(addrType string, addr *graphPhysicalAddress) {
		if addr.isEmpty() {
			return
		}
		sb.WriteString(fmt.Sprintf("ADR;TYPE=%s:;;%s;%s;%s;%s;%s\r\n",
			addrType,
			escapeVCardValue(strings.TrimSpace(addr.Street)),
			escapeVCardValue(strings.TrimSpace(addr.City)),
			escapeVCardValue(strings.TrimSpace(addr.State)),
			escapeVCardValue(strings.TrimSpace(addr.PostalCode)),
			escapeVCardValue(strings.TrimSpace(addr.CountryOrRegion)),
		))
	}
	writeADR("HOME", c.HomeAddress)
	writeADR("WORK", c.BusinessAddress)
	writeADR("OTHER", c.OtherAddress)

	// Organisation & job title.
	company := strings.TrimSpace(c.CompanyName)
	dept := strings.TrimSpace(c.Department)
	if company != "" || dept != "" {
		if dept != "" {
			sb.WriteString(fmt.Sprintf("ORG:%s;%s\r\n", escapeVCardValue(company), escapeVCardValue(dept)))
		} else {
			sb.WriteString(fmt.Sprintf("ORG:%s\r\n", escapeVCardValue(company)))
		}
	}
	if jobTitle := strings.TrimSpace(c.JobTitle); jobTitle != "" {
		sb.WriteString("TITLE:")
		sb.WriteString(escapeVCardValue(jobTitle))
		sb.WriteString("\r\n")
	}

	// Birthday (YYYY-MM-DD).
	if bday := formatGraphBirthday(c.Birthday); bday != "" {
		sb.WriteString("BDAY:")
		sb.WriteString(bday)
		sb.WriteString("\r\n")
	}

	// Website URL.
	if homepage := escapeVCardURI(c.BusinessHomePage); homepage != "" {
		sb.WriteString("URL:")
		sb.WriteString(homepage)
		sb.WriteString("\r\n")
	}

	// Categories.
	var cats []string
	for _, cat := range c.Categories {
		if trimmed := strings.TrimSpace(cat); trimmed != "" {
			cats = append(cats, escapeVCardValue(trimmed))
		}
	}
	if len(cats) > 0 {
		sb.WriteString("CATEGORIES:")
		sb.WriteString(strings.Join(cats, ","))
		sb.WriteString("\r\n")
	}

	// Personal notes.
	if notes := strings.TrimSpace(c.PersonalNotes); notes != "" {
		sb.WriteString("NOTE:")
		sb.WriteString(escapeVCardValue(notes))
		sb.WriteString("\r\n")
	}

	// Revision timestamp.
	if modified, err := time.Parse(time.RFC3339, strings.TrimSpace(c.LastModifiedDateTime)); err == nil {
		sb.WriteString("REV:")
		sb.WriteString(modified.UTC().Format("20060102T150405Z"))
		sb.WriteString("\r\n")
	}

	sb.WriteString("END:VCARD\r\n")

	// Detect unmappable Outlook-specific properties in deterministic order.
	var dropped []string
	if hasNonEmptyString(c.IMAddresses) {
		dropped = append(dropped, "imAddresses")
	}
	if strings.TrimSpace(c.Manager) != "" {
		dropped = append(dropped, "manager")
	}
	if strings.TrimSpace(c.AssistantName) != "" {
		dropped = append(dropped, "assistantName")
	}
	if strings.TrimSpace(c.SpouseName) != "" {
		dropped = append(dropped, "spouseName")
	}
	if hasNonEmptyString(c.Children) {
		dropped = append(dropped, "children")
	}
	if strings.TrimSpace(c.OfficeLocation) != "" {
		dropped = append(dropped, "officeLocation")
	}
	if strings.TrimSpace(c.Profession) != "" {
		dropped = append(dropped, "profession")
	}
	if strings.TrimSpace(c.YomiGivenName) != "" {
		dropped = append(dropped, "yomiGivenName")
	}
	if strings.TrimSpace(c.YomiSurname) != "" {
		dropped = append(dropped, "yomiSurname")
	}
	if strings.TrimSpace(c.YomiCompanyName) != "" {
		dropped = append(dropped, "yomiCompanyName")
	}
	if strings.TrimSpace(c.Initials) != "" {
		dropped = append(dropped, "initials")
	}
	if strings.TrimSpace(c.FileAs) != "" {
		dropped = append(dropped, "fileAs")
	}

	return sb.String(), dropped
}

func formatGraphBirthday(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC().Format("2006-01-02")
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t.Format("2006-01-02")
	}
	return ""
}
