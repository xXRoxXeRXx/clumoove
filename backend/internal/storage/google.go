package storage

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/calendar/v3"
	"google.golang.org/api/drive/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/api/people/v1"

	"backend/internal/version"
)

type GoogleProvider struct {
	catalogueTraits
	driveService    *drive.Service
	calendarService *calendar.Service
	peopleService   *people.Service
	httpClient      *http.Client
	pathCache       *boundedStringCache // path string -> folderID string
}

var _ StorageProvider = (*GoogleProvider)(nil)

func isGoogleAuthError(err error) bool {
	if err == nil {
		return false
	}
	var gErr *googleapi.Error
	if errors.As(err, &gErr) {
		// Drive also returns 403 for quota exhaustion and authorization failures.
		// Neither condition proves that the OAuth credential is invalid; only a
		// 401 response is an authentication failure.
		return gErr.Code == http.StatusUnauthorized
	}
	// The OAuth library's invalid_grant is not wrapped in googleapi.Error.
	// Avoid substring matching HTTP status values: an unrelated provider error
	// can contain "401" or "forbidden" without being an expired credential.
	return strings.Contains(strings.ToLower(err.Error()), "invalid_grant")
}

func isGoogleRateLimitError(err error) bool {
	var gErr *googleapi.Error
	if !errors.As(err, &gErr) {
		return false
	}
	if gErr.Code == http.StatusTooManyRequests {
		return true
	}
	for _, detail := range gErr.Errors {
		switch detail.Reason {
		case "rateLimitExceeded", "userRateLimitExceeded", "dailyLimitExceeded", "quotaExceeded":
			return true
		}
	}
	return false
}

func isGooglePermanentTransferError(err error) bool {
	var gErr *googleapi.Error
	if !errors.As(err, &gErr) {
		return false
	}
	if gErr.Code == http.StatusBadRequest || gErr.Code == http.StatusNotFound {
		return true
	}
	for _, detail := range gErr.Errors {
		switch detail.Reason {
		case "exportSizeLimitExceeded", "badRequest", "fileNotDownloadable", "notFound", "fileNotFound":
			return true
		}
	}
	return false
}

// wrapGoogleError translates Google API authentication failures to ErrAuth while
// retaining the original error for diagnostics.
func wrapGoogleError(operation string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrAuth) {
		return err
	}
	if isGoogleAuthError(err) {
		return fmt.Errorf("%s: %w: %w", operation, ErrAuth, err)
	}
	if isGoogleRateLimitError(err) {
		// Drive quota responses do not reliably include Retry-After. Its
		// per-minute quota window makes one minute the conservative minimum.
		var apiErr *googleapi.Error
		errors.As(err, &apiErr)
		slog.Warn("google_drive_quota_limited",
			slog.String("operation", operation),
			slog.Int("status_code", apiErr.Code),
			slog.Duration("retry_after", time.Minute),
		)
		return fmt.Errorf("%s: %w: %w", operation, &RetryAfterError{After: time.Minute}, err)
	}
	if isGooglePermanentTransferError(err) {
		return fmt.Errorf("%s: %w: %w", operation, ErrPermanentTransfer, err)
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func NewGoogleProvider(ctx context.Context, token string) (*GoogleProvider, error) {
	if token == "" {
		return nil, fmt.Errorf("google provider requires an oauth token")
	}

	baseClient := newFixedEndpointClient(providerHTTPOptions{
		Transport: func(tr *http.Transport) {
			tr.ExpectContinueTimeout = 0
			tr.ResponseHeaderTimeout = 0
		},
		WrapTransport: newUserAgentTransport,
		Retry:         true,
	})
	ctxWithClient := context.WithValue(ctx, oauth2.HTTPClient, baseClient)

	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token})
	client := oauth2.NewClient(ctxWithClient, ts)

	driveSvc, err := drive.NewService(ctx, option.WithHTTPClient(client), option.WithUserAgent(version.UserAgent()))
	if err != nil {
		return nil, fmt.Errorf("failed to create drive service: %v", err)
	}

	calendarSvc, err := calendar.NewService(ctx, option.WithHTTPClient(client), option.WithUserAgent(version.UserAgent()))
	if err != nil {
		return nil, fmt.Errorf("failed to create calendar service: %v", err)
	}
	peopleSvc, err := people.NewService(ctx, option.WithHTTPClient(client), option.WithUserAgent(version.UserAgent()))
	if err != nil {
		return nil, fmt.Errorf("failed to create people service: %v", err)
	}

	return &GoogleProvider{
		driveService:    driveSvc,
		calendarService: calendarSvc,
		peopleService:   peopleSvc,
		httpClient:      client,
		pathCache:       newBoundedStringCache(5000),
	}, nil
}

func (p *GoogleProvider) Close() error {
	if p.httpClient != nil {
		p.httpClient.CloseIdleConnections()
	}
	return nil
}

func (p *GoogleProvider) Connect(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// Verify Drive access
	if _, err := p.driveService.About.Get().Fields("user").Context(ctx).Do(); err != nil {
		return false, wrapGoogleError("google drive connect", err)
	}
	return true, nil
}

func (p *GoogleProvider) GetDirectoryListing(ctx context.Context, resourceType, dirPath string) ([]CloudResource, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var resources []CloudResource
	switch resourceType {
	case "files":
		parentID := "root"
		if dirPath != "/" && dirPath != "" {
			id, err := p.resolveDrivePath(ctx, dirPath)
			if err != nil {
				return nil, err
			}
			parentID = id
		}
		query := fmt.Sprintf("'%s' in parents and trashed = false", parentID)
		var pageToken string
		for {
			call := p.driveService.Files.List().
				Q(query).
				Fields("nextPageToken, files(id, name, mimeType, size, modifiedTime, md5Checksum, description)").
				Context(ctx)
			if pageToken != "" {
				call = call.PageToken(pageToken)
			}
			result, err := call.Do()
			if err != nil {
				return nil, wrapGoogleError("google drive listing", err)
			}
			for _, f := range result.Files {
				isDir := f.MimeType == "application/vnd.google-apps.folder"
				modTime, _ := time.Parse(time.RFC3339, f.ModifiedTime)
				displayName := f.Name
				size := f.Size
				if _, ext := googleDocsExtension(f.MimeType); ext != "" {
					if !strings.HasSuffix(displayName, ext) {
						displayName += ext
					}
					size = 0 // Google Workspace files do not have a pre-determined export size
				}
				metadata := FileMetadata{Description: f.Description}
				if _, ext := googleDocsExtension(f.MimeType); ext != "" {
					metadata.CustomProps = map[string]string{"google_workspace_export": "true"}
				}

				fullPath := displayName
				if dirPath == "/" || dirPath == "" {
					fullPath = "/" + displayName
				} else {
					fullPath = strings.TrimSuffix(dirPath, "/") + "/" + displayName
				}

				resources = append(resources, CloudResource{
					Path:         fullPath,
					Name:         displayName,
					Size:         size,
					IsDir:        isDir,
					Hash:         googleMD5Hash(f.Md5Checksum),
					LastModified: modTime,
					Metadata:     metadata,
				})
			}
			if result.NextPageToken == "" {
				break
			}
			pageToken = result.NextPageToken
		}

	case "calendars":
		if dirPath == "/" || dirPath == "" {
			var pageToken string
			for {
				call := p.calendarService.CalendarList.List().MaxResults(250).Context(ctx)
				if pageToken != "" {
					call = call.PageToken(pageToken)
				}
				list, err := call.Do()
				if err != nil {
					return nil, wrapGoogleError("google calendar listing", err)
				}
				for _, c := range list.Items {
					resources = append(resources, CloudResource{
						Path:         "/" + c.Id,
						Name:         c.Summary,
						Size:         0,
						IsDir:        true,
						Hash:         c.Etag,
						LastModified: time.Now(),
					})
				}
				if list.NextPageToken == "" {
					break
				}
				pageToken = list.NextPageToken
			}
		} else {
			calendarID := strings.TrimPrefix(dirPath, "/")
			var pageToken string
			for {
				call := p.calendarService.Events.List(calendarID).
					Fields("nextPageToken, items(id, summary, updated, etag)").
					Context(ctx)
				if pageToken != "" {
					call = call.PageToken(pageToken)
				}
				events, err := call.Do()
				if err != nil {
					return nil, wrapGoogleError("google calendar listing", err)
				}
				for _, e := range events.Items {
					modTime, _ := time.Parse(time.RFC3339, e.Updated)
					name := e.Id + ".ics"
					if e.Summary != "" {
						name = e.Summary + ".ics"
					}
					resources = append(resources, CloudResource{
						Path:         dirPath + "/" + e.Id + ".ics",
						Name:         name,
						Size:         0,
						IsDir:        false,
						Hash:         e.Etag,
						LastModified: modTime,
					})
				}
				if events.NextPageToken == "" {
					break
				}
				pageToken = events.NextPageToken
			}
		}

	case "contacts":
		if dirPath == "/" || dirPath == "" {
			resources = append(resources, CloudResource{
				Path:         "/contacts",
				Name:         "All Contacts",
				Size:         0,
				IsDir:        true,
				Hash:         "virtual",
				LastModified: time.Now(),
			})
		} else {
			var pageToken string
			for {
				call := p.peopleService.People.Connections.List("people/me").
					PersonFields("names,emailAddresses,phoneNumbers").
					PageSize(1000).
					Context(ctx)
				if pageToken != "" {
					call = call.PageToken(pageToken)
				}
				res, err := call.Do()
				if err != nil {
					return nil, wrapGoogleError("google contacts listing", err)
				}
				for _, conn := range res.Connections {
					name := "Unknown"
					if len(conn.Names) > 0 {
						name = conn.Names[0].DisplayName
					}
					id := strings.TrimPrefix(conn.ResourceName, "people/")
					resources = append(resources, CloudResource{
						Path:         "/contacts/" + id + ".vcf",
						Name:         name + ".vcf",
						Size:         0,
						IsDir:        false,
						Hash:         conn.Etag,
						LastModified: time.Now(),
					})
				}
				if res.NextPageToken == "" {
					break
				}
				pageToken = res.NextPageToken
			}
		}

	default:
		return nil, fmt.Errorf("unsupported resource type: %s", resourceType)
	}
	return resources, nil
}

func escapeDriveQuery(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	return strings.ReplaceAll(s, "'", "\\'")
}

// driveFolderQuery builds a Drive folder lookup query for the given parent and
// folder name. User-controlled names are escaped via escapeDriveQuery so a name
// containing a single quote cannot break out of the query string. Centralised
// here so every caller escapes input consistently (P1-8).
func driveFolderQuery(parentID, name string) string {
	return fmt.Sprintf("'%s' in parents and name = '%s' and trashed = false and mimeType = 'application/vnd.google-apps.folder'",
		parentID, escapeDriveQuery(name))
}

func (p *GoogleProvider) cachedPath(path string) (string, bool) {
	if p.pathCache == nil {
		return "", false
	}
	return p.pathCache.Get(path)
}

func (p *GoogleProvider) cachePath(path, id string) {
	if p.pathCache != nil {
		p.pathCache.Set(path, id)
	}
}

func (p *GoogleProvider) resolveDrivePath(ctx context.Context, path string) (string, error) {
	cleanPath := strings.Trim(path, "/")
	if cleanPath == "" {
		return "root", nil
	}

	// Try the entire path from cache first
	if val, ok := p.cachedPath(cleanPath); ok {
		return val, nil
	}

	parts := strings.Split(cleanPath, "/")
	currentID := "root"
	currentPath := ""

	for _, part := range parts {
		if part == "" {
			continue
		}
		if currentPath == "" {
			currentPath = part
		} else {
			currentPath = currentPath + "/" + part
		}

		// Check if this segment path is already cached
		if val, ok := p.cachedPath(currentPath); ok {
			currentID = val
			continue
		}

		// If not cached, query Google Drive
		query := driveFolderQuery(currentID, part)
		res, err := p.driveService.Files.List().Q(query).Fields("files(id)").Context(ctx).Do()
		if err != nil {
			return "", wrapGoogleError("google drive path lookup", err)
		}
		if len(res.Files) == 0 {
			return "", fmt.Errorf("google inspect: %w", ErrNotFound)
		}
		currentID = res.Files[0].Id
		p.cachePath(currentPath, currentID)
	}

	return currentID, nil
}

func (p *GoogleProvider) resolveDriveFileID(ctx context.Context, filePath string) (string, error) {
	dirPath, fileName, err := driveParentAndName(filePath)
	if err != nil {
		return "", err
	}
	parentID, err := p.resolveDrivePath(ctx, dirPath)
	if err != nil {
		return "", err
	}

	var candidates []string
	candidates = append(candidates, fileName)

	// If fileName ends with a known Google Doc extension, add the stripped name as a candidate
	for _, ext := range []string{".docx", ".xlsx", ".pptx", ".png", ".pdf"} {
		if strings.HasSuffix(strings.ToLower(fileName), ext) {
			candidates = append(candidates, fileName[:len(fileName)-len(ext)])
			break
		}
	}

	var queryParts []string
	for _, c := range candidates {
		queryParts = append(queryParts, fmt.Sprintf("name = '%s'", escapeDriveQuery(c)))
	}
	nameQuery := "(" + strings.Join(queryParts, " or ") + ")"
	query := fmt.Sprintf("'%s' in parents and %s and trashed = false", parentID, nameQuery)

	res, err := p.driveService.Files.List().Q(query).Fields("files(id, name, mimeType)").Context(ctx).Do()
	if err != nil {
		return "", wrapGoogleError("google drive file lookup", err)
	}
	if len(res.Files) == 0 {
		return "", fmt.Errorf("google inspect: %w", ErrNotFound)
	}

	// Check for exact match (direct name match or Google Doc matching the requested extension)
	for _, f := range res.Files {
		if f.Name == fileName {
			return f.Id, nil
		}
		_, ext := googleDocsExtension(f.MimeType)
		if ext != "" && f.Name+ext == fileName {
			return f.Id, nil
		}
	}

	// Fallback to the first item if no exact match was resolved
	return res.Files[0].Id, nil
}

func driveParentAndName(filePath string) (string, string, error) {
	clean := strings.TrimSuffix(strings.ReplaceAll(filePath, "\\", "/"), "/")
	name := path.Base(clean)
	if name == "." || name == "/" || name == "" {
		return "", "", fmt.Errorf("invalid Google Drive file path: %q", filePath)
	}
	dir := path.Dir(clean)
	if dir == "." || dir == "" {
		dir = "/"
	}
	return dir, name, nil
}

func googleDocsExtension(mimeType string) (exportMIME, extension string) {
	switch mimeType {
	case "application/vnd.google-apps.document":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document", ".docx"
	case "application/vnd.google-apps.spreadsheet":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", ".xlsx"
	case "application/vnd.google-apps.presentation":
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation", ".pptx"
	case "application/vnd.google-apps.drawing":
		return "image/png", ".png"
	default:
		return "", ""
	}
}

func wrapGoogleNotFound(err error) error {
	if errors.Is(err, ErrAuth) || errors.Is(err, ErrNotFound) {
		return err
	}
	var gErr *googleapi.Error
	if errors.As(err, &gErr) && gErr.Code == http.StatusNotFound {
		return fmt.Errorf("google inspect: %w", ErrNotFound)
	}
	return wrapGoogleError("google inspect", err)
}

func (p *GoogleProvider) InspectResource(ctx context.Context, resourceType, path string) (CloudResource, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	switch resourceType {
	case "files":
		id, err := p.resolveDriveFileID(ctx, path)
		if err != nil {
			return CloudResource{}, wrapGoogleNotFound(err)
		}
		f, err := p.driveService.Files.Get(id).Fields("id, name, mimeType, size, modifiedTime, md5Checksum, description").Context(ctx).Do()
		if err != nil {
			return CloudResource{}, wrapGoogleNotFound(err)
		}
		isDir := f.MimeType == "application/vnd.google-apps.folder"
		modTime, _ := time.Parse(time.RFC3339, f.ModifiedTime)

		displayName := f.Name
		size := f.Size
		if _, ext := googleDocsExtension(f.MimeType); ext != "" {
			if !strings.HasSuffix(displayName, ext) {
				displayName += ext
			}
			size = 0 // Google Workspace files do not have a pre-determined export size
		}

		hashVal := googleMD5Hash(f.Md5Checksum)

		metadata := FileMetadata{Description: f.Description}
		if _, ext := googleDocsExtension(f.MimeType); ext != "" {
			metadata.CustomProps = map[string]string{"google_workspace_export": "true"}
		}
		return CloudResource{
			Path:         path,
			Name:         displayName,
			Size:         size,
			IsDir:        isDir,
			Hash:         hashVal,
			LastModified: modTime,
			Metadata:     metadata,
		}, nil
	default:
		return CloudResource{}, fmt.Errorf("InspectResource not implemented for %s", resourceType)
	}
}

// ResolveResourceSize obtains the Content-Length of a Google Workspace export.
// Drive listings intentionally omit export sizes, but treating them as zero
// makes the processor reject every non-empty export after upload.
func (p *GoogleProvider) ResolveResourceSize(ctx context.Context, resourceType, resourcePath string) (int64, error) {
	if resourceType != "files" {
		return 0, fmt.Errorf("resource size resolution is unsupported for %s", resourceType)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	id, err := p.resolveDriveFileID(ctx, resourcePath)
	if err != nil {
		return 0, err
	}
	file, err := p.driveService.Files.Get(id).Fields("mimeType,size").Context(ctx).Do()
	if err != nil {
		return 0, wrapGoogleError("google drive size lookup", err)
	}
	exportMIME, _ := googleDocsExtension(file.MimeType)
	if exportMIME == "" {
		return file.Size, nil
	}
	response, err := p.driveService.Files.Export(id, exportMIME).Context(ctx).Download()
	if err != nil {
		return 0, wrapGoogleError("google drive export size lookup", err)
	}
	defer response.Body.Close()
	if response.ContentLength < 0 {
		return 0, fmt.Errorf("google export did not provide a content length")
	}
	return response.ContentLength, nil
}

func googleMD5Hash(value string) string {
	// InspectResource may receive a normalized value from a caller, while the
	// Drive listing API returns a raw MD5 checksum.
	if value == "" || strings.HasPrefix(strings.ToUpper(value), "MD5:") {
		return value
	}
	return "MD5:" + value
}

func (p *GoogleProvider) StreamDownload(ctx context.Context, resourceType, filePath string) (io.ReadCloser, error) {
	switch resourceType {
	case "files":
		id, err := p.resolveDriveFileID(ctx, filePath)
		if err != nil {
			return nil, err
		}

		fileMeta, err := p.driveService.Files.Get(id).Fields("mimeType").Context(ctx).Do()
		if err != nil {
			return nil, wrapGoogleError("google drive download metadata", err)
		}

		exportMIME, _ := googleDocsExtension(fileMeta.MimeType)
		if exportMIME != "" {
			resp, err := p.driveService.Files.Export(id, exportMIME).Context(ctx).Download()
			if err != nil {
				return nil, wrapGoogleError("google drive export download", err)
			}
			return resp.Body, nil
		}

		resp, err := p.driveService.Files.Get(id).Context(ctx).Download()
		if err != nil {
			return nil, wrapGoogleError("google drive download", err)
		}
		return resp.Body, nil

	case "calendars":
		parts := strings.Split(strings.TrimPrefix(filePath, "/"), "/")
		if len(parts) == 2 {
			calendarID := parts[0]
			eventID := strings.TrimSuffix(parts[1], ".ics")
			event, err := p.calendarService.Events.Get(calendarID, eventID).Context(ctx).Do()
			if err != nil {
				return nil, wrapGoogleError("google calendar download", err)
			}
			icsData := formatEventToICS(event)
			return io.NopCloser(strings.NewReader(icsData)), nil
		}
		return nil, fmt.Errorf("invalid calendar event path: %s", filePath)

	case "contacts":
		parts := strings.Split(strings.TrimPrefix(filePath, "/"), "/")
		if len(parts) == 2 && parts[0] == "contacts" {
			personID := "people/" + strings.TrimSuffix(parts[1], ".vcf")
			person, err := p.peopleService.People.Get(personID).
				PersonFields("names,emailAddresses,phoneNumbers").
				Context(ctx).Do()
			if err != nil {
				return nil, wrapGoogleError("google contact download", err)
			}
			vcfData := formatPersonToVCF(person)
			return io.NopCloser(strings.NewReader(vcfData)), nil
		}
		return nil, fmt.Errorf("invalid contact path: %s", filePath)

	default:
		return nil, fmt.Errorf("StreamDownload not implemented for %s", resourceType)
	}
}

// StreamDownloadRange implements RangeDownloader for GoogleProvider.
func (p *GoogleProvider) StreamDownloadRange(ctx context.Context, resourceType, filePath string, offset, length int64) (io.ReadCloser, error) {
	if resourceType != "files" {
		return nil, fmt.Errorf("resource type %s not supported for range download", resourceType)
	}
	rangeHeader, err := FormatByteRangeHeader(offset, length)
	if err != nil {
		return nil, err
	}
	id, err := p.resolveDriveFileID(ctx, filePath)
	if err != nil {
		return nil, err
	}

	call := p.driveService.Files.Get(id).Context(ctx)
	call.Header().Set("Range", rangeHeader)
	resp, err := call.Download()
	if err != nil {
		return nil, wrapGoogleError("google drive download range", err)
	}

	return ValidateHTTPRangeResponse(resp, offset, length)
}

func (p *GoogleProvider) StreamUpload(ctx context.Context, resourceType, filePath string, stream io.Reader, size int64) error {
	return p.StreamUploadChunked(ctx, resourceType, filePath, stream, size, nil)
}

func (p *GoogleProvider) StreamUploadChunked(ctx context.Context, resourceType, filePath string, stream io.Reader, size int64, progressChan chan<- int64) error {
	switch resourceType {
	case "files":
		// File and directory tasks are processed concurrently. Do not rely on a
		// separate mkdir task having completed before this upload starts.
		if err := p.CreateParentDirectories(ctx, resourceType, filePath); err != nil {
			return err
		}

		dirPath, fileName, err := driveParentAndName(filePath)
		if err != nil {
			return err
		}

		parentID, err := p.resolveDrivePath(ctx, dirPath)
		if err != nil {
			return err
		}

		f := &drive.File{
			Name:    fileName,
			Parents: []string{parentID},
		}

		var uploadStream io.Reader = stream
		if progressChan != nil {
			uploadStream = &ProgressReader{Reader: stream, ProgressChan: progressChan}
		}

		_, err = p.driveService.Files.Create(f).Context(ctx).Media(uploadStream).Do()
		return wrapGoogleError("google drive upload", err)

	case "calendars":
		parts := strings.Split(strings.TrimPrefix(filePath, "/"), "/")
		if len(parts) == 2 {
			calendarID := parts[0]
			event, err := parseICS(stream)
			if err != nil {
				return fmt.Errorf("failed to parse ICS: %w", err)
			}

			// Overwrite conflict strategy (Finding 15)
			if event.ICalUID != "" {
				existingList, err := p.calendarService.Events.List(calendarID).ICalUID(event.ICalUID).Context(ctx).Do()
				if err != nil {
					return wrapGoogleError("google calendar event lookup", err)
				}
				if len(existingList.Items) > 0 {
					_, err = p.calendarService.Events.Update(calendarID, existingList.Items[0].Id, event).Context(ctx).Do()
					return wrapGoogleError("google calendar update", err)
				}
			}

			_, err = p.calendarService.Events.Insert(calendarID, event).Context(ctx).Do()
			return wrapGoogleError("google calendar insert", err)
		}
		return fmt.Errorf("invalid calendar event path: %s", filePath)

	case "contacts":
		person, err := parseVCF(stream)
		if err != nil {
			return fmt.Errorf("failed to parse VCF: %w", err)
		}

		// Overwrite conflict strategy (Finding 15)
		resourceName, err := p.findExistingContact(ctx, person)
		if err != nil {
			return err
		}
		if resourceName != "" {
			existing, err := p.peopleService.People.Get(resourceName).PersonFields("names,emailAddresses,phoneNumbers,metadata").Context(ctx).Do()
			if err != nil {
				return wrapGoogleError("google contact lookup", err)
			}
			person.Etag = existing.Etag
			_, err = p.peopleService.People.UpdateContact(resourceName, person).UpdatePersonFields("names,emailAddresses,phoneNumbers").Context(ctx).Do()
			return wrapGoogleError("google contact update", err)
		}

		_, err = p.peopleService.People.CreateContact(person).Context(ctx).Do()
		return wrapGoogleError("google contact create", err)

	default:
		return fmt.Errorf("StreamUpload not implemented for %s", resourceType)
	}
}

func (p *GoogleProvider) FileExists(ctx context.Context, resourceType, filePath string) (bool, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if resourceType == "files" {
		res, err := p.InspectResource(ctx, resourceType, filePath)
		if err != nil {
			var gErr *googleapi.Error
			if errors.As(err, &gErr) && gErr.Code == http.StatusNotFound {
				return false, 0, nil
			}
			if strings.Contains(strings.ToLower(err.Error()), "not found") {
				return false, 0, nil
			}
			return false, 0, err
		}
		return true, res.Size, nil
	}
	return false, 0, fmt.Errorf("FileExists not implemented for %s", resourceType)
}

func (p *GoogleProvider) DeleteFile(ctx context.Context, resourceType, filePath string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	switch resourceType {
	case "files":
		id, err := p.resolveDriveFileID(ctx, filePath)
		if err != nil {
			return err
		}
		return wrapGoogleError("google drive delete", p.driveService.Files.Delete(id).Context(ctx).Do())
	default:
		return fmt.Errorf("DeleteFile not implemented for %s", resourceType)
	}
}

func (p *GoogleProvider) RenameFile(ctx context.Context, resourceType, oldPath, newPath string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if resourceType != "files" {
		return fmt.Errorf("RenameFile not implemented for %s", resourceType)
	}
	id, err := p.resolveDriveFileID(ctx, oldPath)
	if err != nil {
		return err
	}
	oldDir, _, err := driveParentAndName(oldPath)
	if err != nil {
		return err
	}
	newDir, newName, err := driveParentAndName(newPath)
	if err != nil {
		return err
	}
	if err := p.CreateDirectory(ctx, resourceType, newDir); err != nil {
		return err
	}
	oldParentID, err := p.resolveDrivePath(ctx, oldDir)
	if err != nil {
		return err
	}
	newParentID, err := p.resolveDrivePath(ctx, newDir)
	if err != nil {
		return err
	}
	if existingID, err := p.findExactDriveFileID(ctx, newParentID, newName); err != nil {
		return err
	} else if existingID != "" && existingID != id {
		if err := p.driveService.Files.Delete(existingID).Context(ctx).Do(); err != nil {
			return wrapGoogleError("google drive replace destination", err)
		}
	}

	f := &drive.File{
		Name: newName,
	}
	call := p.driveService.Files.Update(id, f).Context(ctx)
	if oldParentID != newParentID {
		call = call.AddParents(newParentID).RemoveParents(oldParentID)
	}
	_, err = call.Do()
	return wrapGoogleError("google drive rename", err)
}

func (p *GoogleProvider) findExactDriveFileID(ctx context.Context, parentID, name string) (string, error) {
	query := fmt.Sprintf("'%s' in parents and name = '%s' and trashed = false", parentID, escapeDriveQuery(name))
	result, err := p.driveService.Files.List().Q(query).Fields("files(id,name)").PageSize(1000).Context(ctx).Do()
	if err != nil {
		return "", wrapGoogleError("google drive destination lookup", err)
	}
	for _, file := range result.Files {
		if file.Name == name {
			return file.Id, nil
		}
	}
	return "", nil
}

func (p *GoogleProvider) VerificationMode() VerificationMode {
	if p == nil {
		return defaultProviderCatalogue.verificationMode("google")
	}
	return p.catalogueTraits.verificationMode("google")
}

func (p *GoogleProvider) SupportsAtomicRename() bool {
	if p == nil {
		return defaultProviderCatalogue.supportsAtomicRename("google")
	}
	return p.catalogueTraits.supportsAtomicRename("google")
}

func (p *GoogleProvider) GetFileHash(ctx context.Context, resourceType, filePath string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if resourceType == "files" {
		res, err := p.InspectResource(ctx, resourceType, filePath)
		if err != nil {
			return "", err
		}
		if res.Hash != "" {
			if !strings.HasPrefix(strings.ToUpper(res.Hash), "MD5:") {
				return "MD5:" + res.Hash, nil
			}
			return res.Hash, nil
		}
		return "", nil
	}
	return "", nil
}

func (p *GoogleProvider) CreateParentDirectories(ctx context.Context, resourceType, filePath string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if resourceType != "files" {
		return nil
	}
	lastSlash := strings.LastIndex(filePath, "/")
	if lastSlash <= 0 {
		return nil
	}
	dirPath := filePath[:lastSlash]
	return p.CreateDirectory(ctx, resourceType, dirPath)
}

func (p *GoogleProvider) CreateDirectory(ctx context.Context, resourceType, dirPath string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if resourceType != "files" {
		return fmt.Errorf("CreateDirectory not implemented for %s", resourceType)
	}

	parts := strings.Split(strings.Trim(dirPath, "/"), "/")
	currentID := "root"
	currentPath := ""
	for _, part := range parts {
		if part == "" {
			continue
		}
		if currentPath == "" {
			currentPath = part
		} else {
			currentPath += "/" + part
		}
		if cachedID, ok := p.cachedPath(currentPath); ok {
			currentID = cachedID
			continue
		}
		query := driveFolderQuery(currentID, part)
		res, err := p.driveService.Files.List().Q(query).Fields("files(id)").Context(ctx).Do()
		if err != nil {
			return wrapGoogleError("google drive directory lookup", err)
		}
		if len(res.Files) == 0 {
			f := &drive.File{
				Name:     part,
				MimeType: "application/vnd.google-apps.folder",
				Parents:  []string{currentID},
			}
			created, err := p.driveService.Files.Create(f).Context(ctx).Do()
			if err != nil {
				return wrapGoogleError("google drive directory create", err)
			}
			currentID = created.Id
		} else {
			currentID = res.Files[0].Id
		}
		p.cachePath(currentPath, currentID)
	}
	return nil
}

// Helpers for ICS/VCF conversions

func formatEventToICS(e *calendar.Event) string {
	var sb strings.Builder
	sb.WriteString("BEGIN:VCALENDAR\r\n")
	sb.WriteString("VERSION:2.0\r\n")
	sb.WriteString("PRODID:-//Clumoove//NONSGML v1.0//EN\r\n")
	sb.WriteString("BEGIN:VEVENT\r\n")
	sb.WriteString(fmt.Sprintf("UID:%s\r\n", e.Id))

	formatTime := func(tStr string) string {
		if tStr == "" {
			return ""
		}
		t, err := time.Parse(time.RFC3339, tStr)
		if err != nil {
			t, err = time.Parse("2006-01-02", tStr)
			if err != nil {
				return ""
			}
			return t.Format("20060102")
		}
		return t.UTC().Format("20060102T150405Z")
	}

	dtstamp := formatTime(e.Created)
	if dtstamp == "" {
		dtstamp = time.Now().UTC().Format("20060102T150405Z")
	}
	sb.WriteString(fmt.Sprintf("DTSTAMP:%s\r\n", dtstamp))

	if e.Start != nil {
		if e.Start.DateTime != "" {
			sb.WriteString(fmt.Sprintf("DTSTART:%s\r\n", formatTime(e.Start.DateTime)))
		} else if e.Start.Date != "" {
			sb.WriteString(fmt.Sprintf("DTSTART;VALUE=DATE:%s\r\n", formatTime(e.Start.Date)))
		}
	}
	if e.End != nil {
		if e.End.DateTime != "" {
			sb.WriteString(fmt.Sprintf("DTEND:%s\r\n", formatTime(e.End.DateTime)))
		} else if e.End.Date != "" {
			sb.WriteString(fmt.Sprintf("DTEND;VALUE=DATE:%s\r\n", formatTime(e.End.Date)))
		}
	}

	if e.Summary != "" {
		sb.WriteString(fmt.Sprintf("SUMMARY:%s\r\n", escapeICSValue(e.Summary)))
	}
	if e.Description != "" {
		sb.WriteString(fmt.Sprintf("DESCRIPTION:%s\r\n", escapeICSValue(e.Description)))
	}
	if e.Location != "" {
		sb.WriteString(fmt.Sprintf("LOCATION:%s\r\n", escapeICSValue(e.Location)))
	}
	sb.WriteString("END:VEVENT\r\n")
	sb.WriteString("END:VCALENDAR\r\n")
	return sb.String()
}

func escapeICSValue(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, ";", "\\;")
	s = strings.ReplaceAll(s, ",", "\\,")
	s = strings.ReplaceAll(s, "\n", "\\n")
	return s
}

func unescapeICSValue(s string) string {
	s = strings.ReplaceAll(s, "\\n", "\n")
	s = strings.ReplaceAll(s, "\\,", ",")
	s = strings.ReplaceAll(s, "\\;", ";")
	s = strings.ReplaceAll(s, "\\\\", "\\")
	return s
}

// unfoldLines implements RFC 5545 / RFC 6350 line unfolding:
// a CRLF or LF immediately followed by a whitespace character (SPACE or TAB)
// is a fold and must be removed, joining the continuation to the previous line.
func unfoldLines(r io.Reader) ([]string, error) {
	scanner := bufio.NewScanner(r)
	var lines []string
	var current strings.Builder
	for scanner.Scan() {
		raw := scanner.Text()
		// Continuation line: starts with a single space or tab
		if len(raw) > 0 && (raw[0] == ' ' || raw[0] == '\t') {
			current.WriteString(raw[1:])
		} else {
			if current.Len() > 0 {
				lines = append(lines, current.String())
			}
			current.Reset()
			current.WriteString(raw)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if current.Len() > 0 {
		lines = append(lines, current.String())
	}
	return lines, nil
}

func parseICS(r io.Reader) (*calendar.Event, error) {
	event := &calendar.Event{}

	lines, err := unfoldLines(r)
	if err != nil {
		return nil, err
	}
	var inEvent, inAlarm bool
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "BEGIN:VEVENT" {
			inEvent = true
			continue
		}
		if line == "END:VEVENT" {
			inEvent = false
			inAlarm = false
			continue
		}
		if !inEvent {
			continue
		}
		if line == "BEGIN:VALARM" {
			inAlarm = true
			continue
		}
		if line == "END:VALARM" {
			inAlarm = false
			continue
		}
		if inAlarm {
			continue
		}

		parts := strings.SplitN(line, ":", 2)
		if len(parts) < 2 {
			continue
		}
		keyAttr := parts[0]
		value := parts[1]

		key := keyAttr
		if idx := strings.Index(keyAttr, ";"); idx != -1 {
			key = keyAttr[:idx]
		}

		switch key {
		case "UID":
			event.ICalUID = unescapeICSValue(value)
		case "SUMMARY":
			event.Summary = unescapeICSValue(value)
		case "DESCRIPTION":
			event.Description = unescapeICSValue(value)
		case "LOCATION":
			event.Location = unescapeICSValue(value)
		case "DTSTART":
			event.Start = parseICSTime(keyAttr, value)
		case "DTEND":
			event.End = parseICSTime(keyAttr, value)
		}
	}
	return event, nil
}

func parseICSTime(keyAttr, value string) *calendar.EventDateTime {
	edt := &calendar.EventDateTime{}
	if strings.Contains(keyAttr, "VALUE=DATE") {
		if len(value) >= 8 {
			edt.Date = fmt.Sprintf("%s-%s-%s", value[0:4], value[4:6], value[6:8])
		}
	} else {
		if strings.HasSuffix(value, "Z") && len(value) >= 15 {
			t, err := time.Parse("20060102T150405Z", value)
			if err == nil {
				edt.DateTime = t.Format(time.RFC3339)
			}
		} else if len(value) >= 15 {
			t, err := time.Parse("20060102T150405", value[:15])
			if err == nil {
				edt.DateTime = t.Format(time.RFC3339)
			}
		}
	}
	return edt
}

func formatPersonToVCF(p *people.Person) string {
	var sb strings.Builder
	sb.WriteString("BEGIN:VCARD\r\n")
	sb.WriteString("VERSION:3.0\r\n")
	sb.WriteString("FN:")
	if len(p.Names) > 0 {
		sb.WriteString(escapeICSValue(p.Names[0].DisplayName))
		sb.WriteString("\r\n")
		sb.WriteString(fmt.Sprintf("N:%s;%s;;;\r\n", escapeICSValue(p.Names[0].FamilyName), escapeICSValue(p.Names[0].GivenName)))
	} else {
		sb.WriteString("Unknown\r\n")
		sb.WriteString("N:;;;;;\r\n")
	}

	for _, email := range p.EmailAddresses {
		sb.WriteString(fmt.Sprintf("EMAIL;TYPE=INTERNET:%s\r\n", escapeICSValue(email.Value)))
	}
	for _, phone := range p.PhoneNumbers {
		sb.WriteString(fmt.Sprintf("TEL;TYPE=CELL:%s\r\n", escapeICSValue(phone.Value)))
	}
	sb.WriteString("END:VCARD\r\n")
	return sb.String()
}

func parseVCF(r io.Reader) (*people.Person, error) {
	person := &people.Person{}

	lines, err := unfoldLines(r)
	if err != nil {
		return nil, err
	}
	for _, line := range lines {
		line = strings.TrimSpace(line)
		parts := strings.SplitN(line, ":", 2)
		if len(parts) < 2 {
			continue
		}
		keyAttr := parts[0]
		value := parts[1]

		key := keyAttr
		if idx := strings.Index(keyAttr, ";"); idx != -1 {
			key = keyAttr[:idx]
		}

		switch key {
		case "FN":
			if len(person.Names) == 0 {
				person.Names = append(person.Names, &people.Name{})
			}
			person.Names[0].DisplayName = unescapeICSValue(value)
		case "N":
			if len(person.Names) == 0 {
				person.Names = append(person.Names, &people.Name{})
			}
			parts := strings.Split(value, ";")
			if len(parts) > 0 {
				person.Names[0].FamilyName = unescapeICSValue(parts[0])
			}
			if len(parts) > 1 {
				person.Names[0].GivenName = unescapeICSValue(parts[1])
			}
		case "EMAIL":
			person.EmailAddresses = append(person.EmailAddresses, &people.EmailAddress{
				Value: value,
			})
		case "TEL":
			person.PhoneNumbers = append(person.PhoneNumbers, &people.PhoneNumber{
				Value: value,
			})
		}
	}
	return person, nil
}

func (p *GoogleProvider) findExistingContact(ctx context.Context, person *people.Person) (string, error) {
	if len(person.Names) == 0 && len(person.EmailAddresses) == 0 {
		return "", nil
	}

	var query string
	if len(person.Names) > 0 && person.Names[0].DisplayName != "" {
		query = person.Names[0].DisplayName
	} else if len(person.EmailAddresses) > 0 {
		query = person.EmailAddresses[0].Value
	}

	if query == "" {
		return "", nil
	}

	res, err := p.peopleService.People.SearchContacts().Query(query).ReadMask("names,emailAddresses").Context(ctx).Do()
	if err != nil {
		return "", wrapGoogleError("google contact lookup", err)
	}

	for _, match := range res.Results {
		if match.Person == nil {
			continue
		}
		// Match Display Name
		if len(person.Names) > 0 && len(match.Person.Names) > 0 {
			if strings.EqualFold(person.Names[0].DisplayName, match.Person.Names[0].DisplayName) {
				return match.Person.ResourceName, nil
			}
		}
		// Match Email Address
		for _, e1 := range person.EmailAddresses {
			for _, e2 := range match.Person.EmailAddresses {
				if strings.EqualFold(e1.Value, e2.Value) {
					return match.Person.ResourceName, nil
				}
			}
		}
	}

	return "", nil
}

func (p *GoogleProvider) ApplyMetadata(ctx context.Context, resourceType, filePath string, meta FileMetadata) error {
	if resourceType != "files" {
		return nil
	}
	if meta.ModifiedTime.IsZero() && meta.Description == "" {
		return nil
	}
	fileID, err := p.resolveDriveFileID(ctx, filePath)
	if err != nil {
		if errors.Is(err, ErrAuth) {
			return err
		}
		return nil
	}
	update := &drive.File{}
	if !meta.ModifiedTime.IsZero() {
		update.ModifiedTime = meta.ModifiedTime.Format(time.RFC3339)
	}
	if meta.Description != "" {
		update.Description = meta.Description
	}
	_, err = p.driveService.Files.Update(fileID, update).Context(ctx).Do()
	if err != nil {
		err = wrapGoogleError("google metadata update", err)
		if errors.Is(err, ErrAuth) {
			return err
		}
		return nil
	}
	return nil
}
