package storage

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"reflect"
	"runtime"
)

type localUserContextKey struct{}

// WithLocalUserScope attaches a server-derived user ID to a provider context.
// It is intentionally separate from provider credentials and request paths.
func WithLocalUserScope(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, localUserContextKey{}, userID)
}

func localUserID(ctx context.Context) string {
	userID, _ := ctx.Value(localUserContextKey{}).(string)
	return userID
}

// ValidProviders is the ordered list used by API/UI consumers, derived directly
// from the authoritative provider catalogue.
var (
	defaultProviderCatalogue = mustBuildProviderCatalogue(providerCatalogueEntries)
	ValidProviders           = defaultProviderCatalogue.validProviders()
)

// ProviderOptions carries explicit session-specific settings for NewProvider.
type ProviderOptions struct {
	MegaSession         MegaSession
	Threads             int
	OAuthTokenRefresher func(ctx context.Context, force bool) (string, error)
}

// ProviderOption configures a provider created via NewProvider.
type ProviderOption func(*ProviderOptions)

// WithOAuthTokenRefresher supplies a callback that returns a fresh OAuth access
// token for long-lived sessions (such as IMAP XOAUTH2) when a token expires.
func WithOAuthTokenRefresher(fn func(ctx context.Context, force bool) (string, error)) ProviderOption {
	return func(opts *ProviderOptions) {
		if fn != nil {
			opts.OAuthTokenRefresher = fn
		}
	}
}

// WithProviderMegaSession attaches MEGA session material explicitly for
// provider construction instead of passing secrets via context.Context.
// Passing an incomplete session (empty ID or MasterKey) is a no-op.
// The caller retains ownership of session.MasterKey and must clear it
// immediately after provider construction returns.
func WithProviderMegaSession(session MegaSession) ProviderOption {
	if session.ID == "" || len(session.MasterKey) == 0 {
		return func(*ProviderOptions) {}
	}
	return func(opts *ProviderOptions) {
		clear(opts.MegaSession.MasterKey)
		opts.MegaSession = MegaSession{
			ID:        session.ID,
			MasterKey: append([]byte(nil), session.MasterKey...),
		}
	}
}

// WithProviderThreads configures concurrency for providers with parallel
// chunked upload support (such as Nextcloud).
func WithProviderThreads(threads int) ProviderOption {
	return func(opts *ProviderOptions) {
		if threads > 0 {
			opts.Threads = threads
		}
	}
}

// LengthUnit specifies how a provider measures filename or path length limits.
type LengthUnit string

const (
	LengthUnitRunes LengthUnit = "runes"
	LengthUnitBytes LengthUnit = "bytes"
)

// NameRules describes a storage provider's filename and path constraints.
type NameRules struct {
	ForbiddenChars        []rune
	MaxNameLength         int
	NameLengthUnit        LengthUnit
	MaxPathLength         int
	PathLengthUnit        LengthUnit
	CaseInsensitive       bool
	RejectWindowsReserved bool
	TrimWindowsTrailing   bool
	ReplaceUnicodeSymbols bool
	TrimSurroundingSpaces bool
	RejectDotNames        bool
	// CaseDependsOnServer marks providers that count as case-sensitive, although
	// the file system of the server decides, for example WebDAV on Windows.
	CaseDependsOnServer bool
}

// DefaultNameRules returns the fallback name rules used for unknown/unregistered
// providers. Every registered provider in the catalogue declares explicit rules.
func DefaultNameRules() NameRules {
	return NameRules{
		MaxNameLength:  255,
		NameLengthUnit: LengthUnitRunes,
		MaxPathLength:  4096,
		PathLengthUnit: LengthUnitBytes,
	}
}

func validateNameRules(r NameRules) error {
	if r.MaxNameLength <= 0 {
		return fmt.Errorf("MaxNameLength must be positive")
	}
	if r.MaxPathLength <= 0 {
		return fmt.Errorf("MaxPathLength must be positive")
	}
	if r.NameLengthUnit != LengthUnitRunes && r.NameLengthUnit != LengthUnitBytes {
		return fmt.Errorf("NameLengthUnit must be %q or %q", LengthUnitRunes, LengthUnitBytes)
	}
	if r.PathLengthUnit != LengthUnitRunes && r.PathLengthUnit != LengthUnitBytes {
		return fmt.Errorf("PathLengthUnit must be %q or %q", LengthUnitRunes, LengthUnitBytes)
	}
	return nil
}

func cloneNameRules(r NameRules) NameRules {
	if len(r.ForbiddenChars) > 0 {
		cloned := make([]rune, len(r.ForbiddenChars))
		copy(cloned, r.ForbiddenChars)
		r.ForbiddenChars = cloned
	}
	return r
}

// JobKind identifies a background job workflow.
type JobKind string

const (
	JobKindMigration JobKind = "migration"
	JobKindSync      JobKind = "sync"
	JobKindBackup    JobKind = "backup"
	JobKindRestore   JobKind = "restore"
)

// JobSupport describes which background job workflows a provider supports.
type JobSupport struct {
	Migration bool
	Sync      bool
	Backup    bool
	Restore   bool
}

// DailyTransferLimits declares documented per-day transfer quotas for a
// provider (in bytes per day). Zero means no known daily limit.
type DailyTransferLimits struct {
	DownloadBytesPerDay int64 `json:"download_bytes_per_day,omitempty"`
	UploadBytesPerDay   int64 `json:"upload_bytes_per_day,omitempty"`
}

func (j JobSupport) any() bool {
	return j.Migration || j.Sync || j.Backup || j.Restore
}

func (j JobSupport) supports(kind JobKind) bool {
	switch kind {
	case JobKindMigration:
		return j.Migration
	case JobKindSync:
		return j.Sync
	case JobKindBackup:
		return j.Backup
	case JobKindRestore:
		return j.Restore
	default:
		return false
	}
}

var (
	standardJobSupport = JobSupport{Migration: true, Sync: true, Backup: true, Restore: true}

	slashForbiddenChars   = []rune{'/'}
	slashesForbiddenChars = []rune{'\\', '/'}
	windowsForbiddenChars = []rune{'\\', '/', ':', '*', '?', '"', '<', '>', '|'}

	posixNameRules = NameRules{
		ForbiddenChars: slashForbiddenChars,
		MaxNameLength:  255,
		NameLengthUnit: LengthUnitRunes,
		MaxPathLength:  4096,
		PathLengthUnit: LengthUnitBytes,
	}
	serverFileSystemNameRules = NameRules{
		ForbiddenChars:      slashForbiddenChars,
		MaxNameLength:       255,
		NameLengthUnit:      LengthUnitRunes,
		MaxPathLength:       4096,
		PathLengthUnit:      LengthUnitBytes,
		CaseDependsOnServer: true,
	}
	caseInsensitiveSlashNameRules = NameRules{
		ForbiddenChars:  slashForbiddenChars,
		MaxNameLength:   255,
		NameLengthUnit:  LengthUnitRunes,
		MaxPathLength:   4096,
		PathLengthUnit:  LengthUnitBytes,
		CaseInsensitive: true,
	}
	graphWindowsNameRules = NameRules{
		ForbiddenChars:        windowsForbiddenChars,
		MaxNameLength:         255,
		NameLengthUnit:        LengthUnitRunes,
		MaxPathLength:         400,
		PathLengthUnit:        LengthUnitRunes,
		CaseInsensitive:       true,
		RejectWindowsReserved: true,
		TrimWindowsTrailing:   true,
	}
	smbWindowsNameRules = NameRules{
		ForbiddenChars:        windowsForbiddenChars,
		MaxNameLength:         255,
		NameLengthUnit:        LengthUnitRunes,
		MaxPathLength:         4096,
		PathLengthUnit:        LengthUnitBytes,
		CaseInsensitive:       true,
		RejectWindowsReserved: true,
		TrimWindowsTrailing:   true,
	}
)

type providerRegistration struct {
	Type                      string
	RequiresHost              bool
	RequiresHTTPS             bool
	RequiresEgressValidation  bool
	RejectsURLUserinfo        bool
	ValidateURL                  func(urlStr string) error
	IsVirtual                    bool
	Jobs                         JobSupport
	// AllowNoJobs marks providers whose connection/browsing support has landed
	// before their background job workflows are enabled in subsequent tickets.
	AllowNoJobs                  bool
	NameRules                    NameRules
	SupportedResourceTypes       map[string]bool
	SupportedSourceResourceTypes map[string]bool
	SupportsAtomicRename         bool
	OnlySkipConflictStrategy     bool
	VerifiesByTargetResourceID   bool
	DailyLimits                  DailyTransferLimits
	// AcceptsTargetFile reports whether the provider accepts a file with the
	// given name as a migration target. Nil means all file names are accepted.
	AcceptsTargetFile         func(name string) bool
	VerificationMode          VerificationMode
	NativeHash                *NativeHash
	IgnoresListedSourceHash   bool
	// RewritesContent reports target paths whose stored bytes the provider may
	// change after upload. Nil means uploads are stored unchanged.
	RewritesContent           func(targetPath string) bool
	// ReservedPath reports target paths the provider hides from listings as
	// system content. Nil means there are none.
	ReservedPath              func(targetPath string, isDir bool) (string, bool)
	ManagerCapabilities       ManagerCapabilities
	WindowsManagerBlocked     bool
	ManagerPathMutation       bool
	// ManagerUploadInspectsTarget makes shared uploads look up the target path
	// itself instead of matching names in a parent listing. This lets the server
	// apply its own name rules (e.g. case-insensitivity) and avoids listing large
	// directories. InspectResource must return ErrNotFound for missing paths.
	ManagerUploadInspectsTarget bool
	// ManagerReplacesInOneStep reports that RenameFile replaces an existing file,
	// so shared overwrites promote the staged upload without moving the original.
	ManagerReplacesInOneStep bool
	ManagerRootNativeID       string
	ManagerDownloadByNativeID bool
	ManagerSingleOp           func(locator, destination ManagerLocator, name string) bool
	Construct                 func(ctx context.Context, urlStr, username, password string) (StorageProvider, error)
	ConstructWithOptions      func(ctx context.Context, urlStr, username, password string, opts ProviderOptions) (StorageProvider, error)
}

type providerCatalogue struct {
	order   []string
	entries map[string]providerRegistration
}

func mustBuildProviderCatalogue(entries []providerRegistration) *providerCatalogue {
	cat, err := newProviderCatalogue(entries)
	if err != nil {
		panic(err)
	}
	return cat
}

func newProviderCatalogue(entries []providerRegistration) (*providerCatalogue, error) {
	order := make([]string, 0, len(entries))
	byType := make(map[string]providerRegistration, len(entries))
	for _, entry := range entries {
		if entry.Type == "" {
			return nil, fmt.Errorf("provider registration requires a non-empty type")
		}
		if _, exists := byType[entry.Type]; exists {
			return nil, fmt.Errorf("duplicate provider registration: %q", entry.Type)
		}
		if entry.Construct == nil && entry.ConstructWithOptions == nil {
			return nil, fmt.Errorf("provider %q registration requires a constructor", entry.Type)
		}
		if len(entry.SupportedResourceTypes) == 0 {
			return nil, fmt.Errorf("provider %q registration requires at least one supported resource type", entry.Type)
		}
		if entry.RequiresHTTPS && !entry.RequiresHost {
			return nil, fmt.Errorf("provider %q registration requires host when HTTPS is required", entry.Type)
		}
		if entry.RejectsURLUserinfo && !entry.RequiresEgressValidation {
			return nil, fmt.Errorf("provider %q registration requires egress validation when URL userinfo is rejected", entry.Type)
		}
		if entry.VerificationMode == "" {
			return nil, fmt.Errorf("provider %q registration requires a verification mode", entry.Type)
		}
		if err := validateNameRules(entry.NameRules); err != nil {
			return nil, fmt.Errorf("provider %q registration requires valid name rules: %w", entry.Type, err)
		}
		if !entry.Jobs.any() && !entry.AllowNoJobs {
			return nil, fmt.Errorf("provider %q registration requires at least one supported job type", entry.Type)
		}
		entry.NameRules = cloneNameRules(entry.NameRules)
		order = append(order, entry.Type)
		byType[entry.Type] = entry
	}
	return &providerCatalogue{order: order, entries: byType}, nil
}

func (c *providerCatalogue) validProviders() []string {
	out := make([]string, len(c.order))
	copy(out, c.order)
	return out
}

func (c *providerCatalogue) lookup(providerType string) (providerRegistration, bool) {
	entry, ok := c.entries[providerType]
	return entry, ok
}

func (c *providerCatalogue) isValidProvider(providerType string) bool {
	_, ok := c.entries[providerType]
	return ok
}

func (c *providerCatalogue) providerSupportsResourceType(providerType, resourceType string) bool {
	entry, ok := c.entries[providerType]
	return ok && entry.SupportedResourceTypes[resourceType]
}

func (c *providerCatalogue) providerSupportsSourceResourceType(providerType, resourceType string) bool {
	entry, ok := c.entries[providerType]
	return ok && (entry.SupportedResourceTypes[resourceType] || entry.SupportedSourceResourceTypes[resourceType])
}

func (c *providerCatalogue) providerSupportsTargetResourceType(providerType, resourceType string) bool {
	entry, ok := c.entries[providerType]
	return ok && entry.SupportedResourceTypes[resourceType]
}

func (c *providerCatalogue) isVirtualProvider(providerType string) bool {
	entry, ok := c.entries[providerType]
	return ok && entry.IsVirtual
}

func (c *providerCatalogue) nameRulesFor(providerType string) (NameRules, bool) {
	entry, ok := c.entries[providerType]
	if !ok {
		return DefaultNameRules(), false
	}
	return cloneNameRules(entry.NameRules), true
}

func (c *providerCatalogue) jobSupportFor(providerType string) JobSupport {
	entry, ok := c.entries[providerType]
	if !ok {
		return JobSupport{}
	}
	return entry.Jobs
}

func (c *providerCatalogue) providerSupportsJob(providerType string, kind JobKind) bool {
	entry, ok := c.entries[providerType]
	return ok && entry.Jobs.supports(kind)
}

func (c *providerCatalogue) providerSupportsTargetConflictStrategy(providerType, strategy string) bool {
	entry, ok := c.entries[providerType]
	if !ok {
		return false
	}
	if entry.OnlySkipConflictStrategy {
		return strategy == "SKIP"
	}
	return strategy == "SKIP" || strategy == "OVERWRITE" || strategy == "RENAME"
}

func (c *providerCatalogue) targetAcceptsFile(providerType, name string) bool {
	entry, ok := c.entries[providerType]
	if !ok || entry.AcceptsTargetFile == nil {
		return true
	}
	return entry.AcceptsTargetFile(name)
}

func (c *providerCatalogue) targetVerifiesByResourceID(providerType string) bool {
	entry, ok := c.entries[providerType]
	return ok && entry.VerifiesByTargetResourceID
}

// ErrURLContainsCredentials reports a provider URL with userinfo. URLs are
// stored unencrypted and returned to clients, so credentials must only ever
// arrive in the username and password fields.
var ErrURLContainsCredentials = errors.New("provider URL must not contain credentials")

// urlCarriesCredentials also inspects the nested endpoint URL of S3-compatible
// providers. An endpoint that cannot be parsed is not vouched for.
func urlCarriesCredentials(parsed *url.URL) bool {
	if parsed.User != nil {
		return true
	}
	endpoint, err := url.Parse(parsed.Query().Get("endpoint"))
	return err != nil || endpoint.User != nil
}

func (c *providerCatalogue) validateProviderURL(providerType, urlStr string) error {
	entry, ok := c.entries[providerType]
	if !ok {
		return fmt.Errorf("unknown provider %q", providerType)
	}
	if entry.ValidateURL != nil {
		return entry.ValidateURL(urlStr)
	}
	parsed, err := url.Parse(urlStr)
	if err != nil {
		return fmt.Errorf("provider %q requires a valid URL", providerType)
	}
	if urlCarriesCredentials(parsed) {
		return ErrURLContainsCredentials
	}
	if !entry.RequiresHost {
		return nil
	}
	if parsed.Hostname() == "" {
		return fmt.Errorf("provider %q requires a valid URL with a host", providerType)
	}
	if entry.RequiresHTTPS && parsed.Scheme != "https" {
		return fmt.Errorf("provider %q requires an HTTPS URL", providerType)
	}
	return nil
}

func (c *providerCatalogue) supportsAtomicRename(providerType string) bool {
	entry, ok := c.lookup(providerType)
	return ok && entry.SupportsAtomicRename
}

func (c *providerCatalogue) verificationMode(providerType string) VerificationMode {
	entry, ok := c.lookup(providerType)
	if !ok {
		return VerificationNone
	}
	return entry.VerificationMode
}

type catalogueTraits struct {
	catalogue    *providerCatalogue
	providerType string
}

type catalogueTraitsBinder interface {
	bindCatalogueTraits(*providerCatalogue, string)
}

func (t *catalogueTraits) bindCatalogueTraits(c *providerCatalogue, providerType string) {
	if t == nil {
		return
	}
	t.catalogue = c
	t.providerType = providerType
}

func (t *catalogueTraits) resolveCatalogueProvider(fallback string) (*providerCatalogue, string) {
	c := defaultProviderCatalogue
	if t != nil && t.catalogue != nil {
		c = t.catalogue
	}
	if t != nil && t.providerType != "" {
		return c, t.providerType
	}
	return c, fallback
}

func (t *catalogueTraits) supportsAtomicRename(fallback string) bool {
	c, providerType := t.resolveCatalogueProvider(fallback)
	return c.supportsAtomicRename(providerType)
}

func (t *catalogueTraits) verificationMode(fallback string) VerificationMode {
	c, providerType := t.resolveCatalogueProvider(fallback)
	return c.verificationMode(providerType)
}

func (c *providerCatalogue) newProvider(ctx context.Context, providerType, urlStr, username, password string, opts ...ProviderOption) (StorageProvider, error) {
	entry, exists := c.lookup(providerType)
	if !exists {
		return nil, fmt.Errorf("unsupported provider type: %q", providerType)
	}

	var providerOpts ProviderOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&providerOpts)
		}
	}
	defer clear(providerOpts.MegaSession.MasterKey)

	// ValidateProviderURL rejects userinfo before a URL is stored, but rows
	// saved before that check may still carry it.
	// URL userinfo is accepted only for host-based providers that use the
	// explicit username/password fields. Extract and remove it before any
	// downstream parser can include the URL in an error. FTPS deliberately
	// rejects URL userinfo as part of its strict connection URL contract.
	if entry.RequiresEgressValidation {
		if parsed, err := url.Parse(urlStr); err == nil && parsed.User != nil {
			if entry.RejectsURLUserinfo {
				return nil, fmt.Errorf("provider %q URL must not contain userinfo", providerType)
			}
			if username == "" {
				username = parsed.User.Username()
			}
			if password == "" {
				if pass, ok := parsed.User.Password(); ok {
					password = pass
				}
			}
			parsed.User = nil
			urlStr = parsed.String()
		}

		// SSRF guard: reject egress to loopback / link-local (and private ranges
		// when MIGRATION_BLOCK_PRIVATE is set) for providers that connect to a
		// user-supplied host.
		if err := validateEgressURLContext(ctx, urlStr); err != nil {
			return nil, err
		}
	}

	var (
		provider StorageProvider
		err      error
	)
	if entry.ConstructWithOptions != nil {
		provider, err = entry.ConstructWithOptions(ctx, urlStr, username, password, providerOpts)
	} else {
		provider, err = entry.Construct(ctx, urlStr, username, password)
	}
	if err != nil {
		return nil, err
	}
	if binder, ok := provider.(catalogueTraitsBinder); ok {
		if v := reflect.ValueOf(provider); v.IsValid() && (v.Kind() != reflect.Ptr || !v.IsNil()) {
			binder.bindCatalogueTraits(c, providerType)
		}
	}
	return provider, nil
}

func (c *providerCatalogue) managerCapabilitiesFor(providerType string) ManagerCapabilities {
	entry, ok := c.entries[providerType]
	if !ok {
		return ManagerCapabilities{}
	}
	if entry.WindowsManagerBlocked && runtime.GOOS == "windows" {
		return ManagerCapabilities{}
	}
	return entry.ManagerCapabilities
}

func (c *providerCatalogue) singleOpClassifier(entry providerRegistration) func(ManagerLocator, ManagerLocator, string) bool {
	if entry.ManagerSingleOp != nil {
		return entry.ManagerSingleOp
	}
	return func(ManagerLocator, ManagerLocator, string) bool { return true }
}

func selectManagerMutator[T any](c *providerCatalogue, providerType string, provider ManagerProvider, build func(providerRegistration) T) (T, bool) {
	if dedicated, ok := provider.(T); ok {
		return dedicated, true
	}
	entry, ok := c.lookup(providerType)
	if !ok || !entry.ManagerPathMutation || (entry.WindowsManagerBlocked && runtime.GOOS == "windows") {
		var zero T
		return zero, false
	}
	return build(entry), true
}

func (c *providerCatalogue) newManagerRenamer(providerType string, provider ManagerProvider) (ManagerRenamer, bool) {
	return selectManagerMutator(c, providerType, provider, func(entry providerRegistration) ManagerRenamer {
		return newPathManagerMutatorWithClassifier(provider, c.singleOpClassifier(entry))
	})
}

func (c *providerCatalogue) newManagerMover(providerType string, provider ManagerProvider) (ManagerMover, bool) {
	return selectManagerMutator(c, providerType, provider, func(entry providerRegistration) ManagerMover {
		return newPathManagerMutatorWithClassifier(provider, c.singleOpClassifier(entry))
	})
}

func (c *providerCatalogue) newManagerCopier(providerType string, provider ManagerProvider) (ManagerCopier, bool) {
	return selectManagerMutator(c, providerType, provider, func(providerRegistration) ManagerCopier {
		return newPathManagerMutator(provider, false)
	})
}

func (c *providerCatalogue) newFileManager(providerType string, provider ManagerProvider) (FileManager, error) {
	entry, ok := c.lookup(providerType)
	if provider == nil || !ok {
		return nil, ErrManagerUnsupported
	}
	return &fileManagerAdapter{
		catalogue:            c,
		providerType:         providerType,
		provider:             provider,
		capabilities:         c.managerCapabilitiesFor(providerType),
		pathSafe:             entry.ManagerPathMutation,
		supportsAtomicRename: entry.SupportsAtomicRename,
		inspectsUploadTarget: entry.ManagerUploadInspectsTarget,
		replacesInOneStep:    entry.ManagerReplacesInOneStep,
		rootNativeID:         entry.ManagerRootNativeID,
		downloadByNativeID:   entry.ManagerDownloadByNativeID,
		cleanupTimeout:       managerCleanupTimeout,
	}, nil
}

// IsValidProvider reports whether p is a supported storage provider.
func IsValidProvider(p string) bool {
	return defaultProviderCatalogue.isValidProvider(p)
}

var providerCatalogueEntries = []providerRegistration{
	{
		Type:                     "nextcloud",
		RequiresHost:             true,
		RequiresHTTPS:            true,
		RequiresEgressValidation: true,
		Jobs:                     standardJobSupport,
		NameRules:                posixNameRules,
		SupportedResourceTypes:   map[string]bool{"files": true, "calendars": true, "contacts": true},
		SupportsAtomicRename:     true,
		VerificationMode:         VerificationSizeOnly,
		ManagerCapabilities:      ManagerCapabilities{Browse: true, NativePagination: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, NativeCopy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: true, ConflictRename: true, Thumbnails: true},
		ManagerPathMutation:      true,
		ManagerUploadInspectsTarget: true,
		ManagerReplacesInOneStep: true,
		ConstructWithOptions: func(_ context.Context, urlStr, username, password string, opts ProviderOptions) (StorageProvider, error) {
			p, err := NewNextcloudProvider(urlStr, username, password)
			if err != nil {
				return nil, err
			}
			if opts.Threads > 0 {
				p.Threads = opts.Threads
			}
			return p, nil
		},
	},
	{
		Type:                     "opencloud",
		RequiresHost:             true,
		RequiresHTTPS:            true,
		RequiresEgressValidation: true,
		Jobs:                     standardJobSupport,
		NameRules:                posixNameRules,
		SupportedResourceTypes:   map[string]bool{"files": true},
		SupportsAtomicRename:     true,
		VerificationMode:         VerificationSizeOnly,
		ManagerCapabilities:      ManagerCapabilities{Browse: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, NativeCopy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: true, ConflictRename: true, Thumbnails: false},
		ManagerPathMutation:      true,
		ManagerUploadInspectsTarget: true,
		ManagerReplacesInOneStep: true,
		ConstructWithOptions: func(_ context.Context, urlStr, username, password string, opts ProviderOptions) (StorageProvider, error) {
			p, err := NewOpenCloudProvider(urlStr, username, password)
			if err != nil {
				return nil, err
			}
			if opts.Threads > 0 {
				p.Threads = opts.Threads
			}
			return p, nil
		},
	},
	{
		Type:                     "webdav",
		IgnoresListedSourceHash:  true,
		RequiresHost:             true,
		RequiresHTTPS:            true,
		RequiresEgressValidation: true,
		Jobs:                     standardJobSupport,
		NameRules:                serverFileSystemNameRules,
		SupportedResourceTypes:   map[string]bool{"files": true},
		SupportsAtomicRename:     true,
		VerificationMode:         VerificationSizeOnly,
		ManagerCapabilities:      ManagerCapabilities{Browse: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, NativeCopy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: true, ConflictRename: true},
		ManagerPathMutation:      true,
		Construct: func(_ context.Context, urlStr, username, password string) (StorageProvider, error) {
			return NewWebDAVProvider(urlStr, username, password)
		},
	},
	{
		Type:                      "dropbox",
		NativeHash:                &nativeHashDropbox,
		Jobs:                      standardJobSupport,
		NameRules:                 caseInsensitiveSlashNameRules,
		SupportedResourceTypes:    map[string]bool{"files": true},
		SupportsAtomicRename:      true,
		VerificationMode:          VerificationCryptographicHash,
		ManagerCapabilities:       ManagerCapabilities{Browse: true, NativePagination: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, NativeCopy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: true, ConflictRename: true, Thumbnails: true},
		ManagerPathMutation:       true,
		ManagerDownloadByNativeID: true,
		Construct: func(_ context.Context, _, _, password string) (StorageProvider, error) {
			return NewDropboxProvider(password)
		},
	},
	{
		Type:                   "google",
		NativeHash:             &nativeHashMD5,
		Jobs:                   standardJobSupport,
		NameRules:              caseInsensitiveSlashNameRules,
		SupportedResourceTypes: map[string]bool{"files": true, "calendars": true, "contacts": true},
		SupportsAtomicRename:   true,
		VerificationMode:       VerificationCryptographicHash,
		ManagerCapabilities:    ManagerCapabilities{Browse: true, NativePagination: true, Download: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, NativeCopy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: true, ConflictRename: true, Thumbnails: true},
		ManagerRootNativeID:    "root",
		Construct: func(ctx context.Context, _, _, password string) (StorageProvider, error) {
			// The OAuth token is passed in the password field for OAuth providers
			return NewGoogleProvider(ctx, password)
		},
	},
	{
		Type:                         "onedrive",
		NativeHash:                   &nativeHashQuickXor,
		Jobs:                         standardJobSupport,
		NameRules:                    graphWindowsNameRules,
		SupportedResourceTypes:       map[string]bool{"files": true},
		SupportedSourceResourceTypes: map[string]bool{"calendars": true, "contacts": true},
		SupportsAtomicRename:         true,
		VerificationMode:       VerificationCryptographicHash,
		ManagerCapabilities:    ManagerCapabilities{Browse: true, NativePagination: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, NativeCopy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: true, ConflictRename: true, Thumbnails: true},
		ManagerPathMutation:    true,
		ManagerUploadInspectsTarget: true,
		Construct: func(_ context.Context, _, _, password string) (StorageProvider, error) {
			return NewOneDriveProvider(password)
		},
	},
	{
		Type:                   "sharepoint",
		NativeHash:             &nativeHashQuickXor,
		ValidateURL:            ValidateSharePointConnectionURL,
		Jobs:                   standardJobSupport,
		NameRules:              graphWindowsNameRules,
		RewritesContent:        isOfficeDocument,
		ReservedPath:           sharePointReservedPath,
		SupportedResourceTypes: map[string]bool{"files": true},
		SupportsAtomicRename:   true,
		VerificationMode:       VerificationCryptographicHash,
		ManagerCapabilities:    ManagerCapabilities{Browse: true, NativePagination: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, NativeCopy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: true, ConflictRename: true, Thumbnails: true},
		ManagerPathMutation:    true,
		ManagerUploadInspectsTarget: true,
		Construct: func(_ context.Context, urlStr, _, password string) (StorageProvider, error) {
			return NewSharePointProvider(urlStr, password)
		},
	},
	{
		Type:       "hidrive",
		NativeHash: &nativeHashHiDrive,
		Jobs:       standardJobSupport,
		// HiDrive runs on ext4 (Linux): case-sensitive, byte-measured limits.
		NameRules: NameRules{
			ForbiddenChars: slashForbiddenChars,
			MaxNameLength:  255,
			NameLengthUnit: LengthUnitBytes,
			MaxPathLength:  1020,
			PathLengthUnit: LengthUnitBytes,
		},
		SupportedResourceTypes: map[string]bool{"files": true},
		SupportsAtomicRename:   true,
		VerificationMode:       VerificationCryptographicHash,
		ManagerCapabilities:    ManagerCapabilities{Browse: true, NativePagination: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, NativeCopy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: true, ConflictRename: true, Thumbnails: true},
		ManagerPathMutation:    true,
		ManagerUploadInspectsTarget: true,
		ManagerReplacesInOneStep: true,
		Construct: func(_ context.Context, _, _, password string) (StorageProvider, error) {
			return NewHiDriveProvider(password)
		},
	},
	{
		Type:                     "smb",
		RequiresHost:             true,
		RequiresEgressValidation: true,
		Jobs:                     standardJobSupport,
		NameRules:                smbWindowsNameRules,
		SupportedResourceTypes:   map[string]bool{"files": true},
		SupportsAtomicRename:     true,
		VerificationMode:         VerificationSizeOnly,
		ManagerCapabilities:      ManagerCapabilities{Browse: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: true, ConflictRename: true},
		ManagerPathMutation:      true,
		Construct: func(_ context.Context, urlStr, username, password string) (StorageProvider, error) {
			return NewSMBProvider(urlStr, username, password)
		},
	},
	{
		Type:         "s3",
		NativeHash:   &nativeHashSHA256,
		RequiresHost: true,
		Jobs:         standardJobSupport,
		NameRules: NameRules{
			MaxNameLength:  1024,
			NameLengthUnit: LengthUnitRunes,
			MaxPathLength:  4096,
			PathLengthUnit: LengthUnitBytes,
		},
		SupportedResourceTypes: map[string]bool{"files": true},
		SupportsAtomicRename:   false,
		VerificationMode:       VerificationSizeOnly,
		ManagerCapabilities:    ManagerCapabilities{Browse: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, NativeCopy: true, DeleteFile: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: false, ConflictRename: true},
		ManagerPathMutation:    true,
		ManagerSingleOp:        func(ManagerLocator, ManagerLocator, string) bool { return false },
		Construct: func(_ context.Context, urlStr, username, password string) (StorageProvider, error) {
			return NewS3Provider(urlStr, username, password)
		},
	},
	{
		Type:                     "sftp",
		RequiresHost:             true,
		RequiresEgressValidation: true,
		Jobs:                     standardJobSupport,
		NameRules:                serverFileSystemNameRules,
		SupportedResourceTypes:   map[string]bool{"files": true},
		SupportsAtomicRename:     true,
		VerificationMode:         VerificationSizeOnly,
		ManagerCapabilities:      ManagerCapabilities{Browse: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: true, ConflictRename: true},
		ManagerPathMutation:      true,
		Construct: func(_ context.Context, urlStr, username, password string) (StorageProvider, error) {
			return NewSFTPProvider(urlStr, username, password)
		},
	},
	{
		Type:                     "ftp",
		RequiresHost:             true,
		RequiresEgressValidation: true,
		RejectsURLUserinfo:       true,
		Jobs:                     standardJobSupport,
		NameRules:                serverFileSystemNameRules,
		SupportedResourceTypes:   map[string]bool{"files": true},
		SupportsAtomicRename:     true,
		VerificationMode:         VerificationSizeOnly,
		ManagerCapabilities:      ManagerCapabilities{Browse: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: true, ConflictRename: true},
		ManagerPathMutation:      true,
		Construct: func(_ context.Context, urlStr, username, password string) (StorageProvider, error) {
			return NewFTPProvider(urlStr, username, password)
		},
	},
	{
		Type:                   "magentacloud",
		Jobs:                   standardJobSupport,
		NameRules:              posixNameRules,
		SupportedResourceTypes: map[string]bool{"files": true},
		SupportsAtomicRename:   true,
		VerificationMode:       VerificationSizeOnly,
		ManagerCapabilities:    ManagerCapabilities{Browse: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, NativeCopy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: true, ConflictRename: true, Thumbnails: true},
		ManagerPathMutation:    true,
		ManagerUploadInspectsTarget: true,
		ManagerReplacesInOneStep: true,
		Construct: func(_ context.Context, _, username, password string) (StorageProvider, error) {
			// MagentaCLOUD has a fixed public WebDAV endpoint, so urlStr is ignored.
			return NewMagentacloudProvider(username, password)
		},
	},
	{
		Type:       "koofr",
		NativeHash: &nativeHashMD5,
		Jobs:       standardJobSupport,
		NameRules: NameRules{
			ForbiddenChars:  slashesForbiddenChars,
			MaxNameLength:   255,
			NameLengthUnit:  LengthUnitRunes,
			MaxPathLength:   4096,
			PathLengthUnit:  LengthUnitBytes,
			CaseInsensitive: true,
		},
		SupportedResourceTypes: map[string]bool{"files": true},
		SupportsAtomicRename:   false,
		VerificationMode:       VerificationCryptographicHash,
		ManagerCapabilities:    ManagerCapabilities{Browse: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, NativeCopy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: false, ConflictRename: true, Thumbnails: true},
		ManagerPathMutation:    true,
		Construct: func(_ context.Context, _, username, password string) (StorageProvider, error) {
			// Koofr has a fixed public endpoint, so urlStr is ignored.
			return NewKoofrProvider(username, password)
		},
	},
	{
		Type:                   "local",
		Jobs:                   standardJobSupport,
		NameRules:              serverFileSystemNameRules,
		SupportedResourceTypes: map[string]bool{"files": true},
		SupportsAtomicRename:   true,
		VerificationMode:       VerificationCryptographicHash,
		ManagerCapabilities:    ManagerCapabilities{Browse: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: true, ConflictRename: true},
		WindowsManagerBlocked:  true,
		ManagerPathMutation:    true,
		Construct: func(ctx context.Context, _, _, _ string) (StorageProvider, error) {
			// Local reads/writes files inside LOCAL_STORAGE_ROOT. It takes no URL,
			// username, or password and performs no network egress (SSRF guard skipped).
			return NewLocalProvider(localUserID(ctx))
		},
	},
	{
		Type:                       "immich",
		RequiresHost:               true,
		RequiresHTTPS:              true,
		RequiresEgressValidation:   true,
		IsVirtual:                  true,
		Jobs:                       JobSupport{Migration: true},
		NameRules:                  DefaultNameRules(),
		SupportedResourceTypes:     map[string]bool{"files": true},
		SupportsAtomicRename:       false,
		OnlySkipConflictStrategy:   true,
		VerifiesByTargetResourceID: true,
		AcceptsTargetFile:          isImmichMedia,
		VerificationMode:           VerificationCryptographicHash,
		ManagerCapabilities:        ManagerCapabilities{Browse: true, NativePagination: true, Download: true, DeleteFile: true, Thumbnails: true},
		Construct: func(_ context.Context, urlStr, _, password string) (StorageProvider, error) {
			return NewImmichProvider(urlStr, password)
		},
	},
	{
		Type:                     "seafile",
		RequiresHost:             true,
		RequiresHTTPS:            true,
		RequiresEgressValidation: true,
		Jobs:                     standardJobSupport,
		NameRules: NameRules{
			ForbiddenChars:        slashForbiddenChars,
			MaxNameLength:         255,
			NameLengthUnit:        LengthUnitRunes,
			MaxPathLength:         4096,
			PathLengthUnit:        LengthUnitBytes,
			ReplaceUnicodeSymbols: true,
		},
		SupportedResourceTypes: map[string]bool{"files": true},
		SupportsAtomicRename:   false,
		VerificationMode:       VerificationSizeOnly,
		ManagerCapabilities:    ManagerCapabilities{Browse: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, NativeCopy: true, DeleteFile: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: false, ConflictRename: true, Thumbnails: true},
		ManagerPathMutation:    true,
		ManagerSingleOp: func(locator, destination ManagerLocator, name string) bool {
			// A renamed cross-directory Seafile item requires move then rename.
			return path.Base(locator.Path) == name || path.Dir(locator.Path) == path.Clean(destination.Path)
		},
		Construct: func(_ context.Context, urlStr, username, password string) (StorageProvider, error) {
			return NewSeafileProvider(urlStr, username, password)
		},
	},
	{
		Type:                   "mega",
		Jobs:                   standardJobSupport,
		NameRules:              posixNameRules, // MEGA limits each path segment to 255 Unicode runes.
		SupportedResourceTypes: map[string]bool{"files": true},
		SupportsAtomicRename:   true,
		VerificationMode:       VerificationSizeOnly,
		ManagerCapabilities:    ManagerCapabilities{Browse: true, Download: true, Archive: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictOverwriteAtomic: true, ConflictRename: true},
		ManagerPathMutation:    true,
		ManagerSingleOp: func(locator, destination ManagerLocator, _ string) bool {
			return path.Dir(locator.Path) == path.Clean(destination.Path)
		},
		ConstructWithOptions: func(_ context.Context, _, username, password string, opts ProviderOptions) (StorageProvider, error) {
			// A missing session is normal for a first MEGA connection; the
			// provider authenticates and establishes one when Connect is called.
			return NewMegaProvider(username, password, opts.MegaSession), nil
		},
	},
	{
		Type:       "box",
		Jobs:       standardJobSupport,
		NameRules: NameRules{
			ForbiddenChars:        slashesForbiddenChars,
			MaxNameLength:         255,
			NameLengthUnit:        LengthUnitRunes,
			MaxPathLength:         4096,
			PathLengthUnit:        LengthUnitBytes,
			CaseInsensitive:       true,
			TrimSurroundingSpaces: true,
			RejectDotNames:        true,
		},
		SupportedResourceTypes: map[string]bool{"files": true},
		SupportsAtomicRename:   false,
		VerificationMode:       VerificationCryptographicHash,
		ManagerCapabilities:    ManagerCapabilities{Browse: true, NativePagination: true, Download: true, Upload: true, Mkdir: true, Rename: true, Move: true, Copy: true, NativeCopy: true, DeleteFile: true, DeleteEmptyDirectory: true, DeleteRecursiveDirectory: true, ConflictSkip: true, ConflictOverwrite: true, ConflictRename: true, Thumbnails: true},
		ManagerRootNativeID:    "0",
		Construct: func(_ context.Context, _, _, password string) (StorageProvider, error) {
			return NewBoxProvider(password)
		},
	},
	{
		Type:                     "imap",
		RequiresHost:             true,
		RequiresEgressValidation: true,
		RejectsURLUserinfo:       true,
		ValidateURL:              ValidateIMAPConnectionURL,
		Jobs:                     JobSupport{Migration: true, Backup: true, Restore: true},
		NameRules:                posixNameRules,
		SupportedResourceTypes:   map[string]bool{"mails": true},
		SupportsAtomicRename:     false,
		OnlySkipConflictStrategy: true,
		VerificationMode:         VerificationSizeOnly,
		Construct: func(ctx context.Context, urlStr, username, password string) (StorageProvider, error) {
			return NewIMAPProvider(ctx, urlStr, username, password)
		},
	},
	{
		Type:                     "gmail",
		ValidateURL:              ValidateGmailConnectionURL,
		Jobs:                     JobSupport{Migration: true, Backup: true, Restore: true},
		NameRules:                posixNameRules,
		SupportedResourceTypes:   map[string]bool{"mails": true},
		SupportsAtomicRename:     false,
		OnlySkipConflictStrategy: true,
		DailyLimits: DailyTransferLimits{
			DownloadBytesPerDay: 2500 * 1000 * 1000, // 2,500 MB/day documented Gmail IMAP download limit
			UploadBytesPerDay:   500 * 1000 * 1000,  // 500 MB/day documented Gmail IMAP upload limit
		},
		VerificationMode: VerificationSizeOnly,
		ConstructWithOptions: func(_ context.Context, urlStr, username, password string, opts ProviderOptions) (StorageProvider, error) {
			return NewGmailProvider(urlStr, username, password, opts.OAuthTokenRefresher)
		},
	},
	{
		Type:                     "outlook",
		Jobs:                     JobSupport{Migration: true, Backup: true, Restore: true},
		NameRules:                posixNameRules,
		SupportedResourceTypes:   map[string]bool{"mails": true},
		SupportsAtomicRename:     false,
		OnlySkipConflictStrategy: true,
		VerificationMode:         VerificationSizeOnly,
		ConstructWithOptions: func(_ context.Context, _, username, password string, opts ProviderOptions) (StorageProvider, error) {
			return NewOutlookIMAPProvider(username, password, opts.OAuthTokenRefresher)
		},
	},
}

// NewManagerRenamer selects a provider's dedicated manager implementation
// before falling back to the path adapter for explicitly path-safe providers.
func NewManagerRenamer(providerType string, provider ManagerProvider) (ManagerRenamer, bool) {
	return defaultProviderCatalogue.newManagerRenamer(providerType, provider)
}

// NewManagerMover selects a provider's dedicated manager implementation
// before falling back to the path adapter for explicitly path-safe providers.
func NewManagerMover(providerType string, provider ManagerProvider) (ManagerMover, bool) {
	return defaultProviderCatalogue.newManagerMover(providerType, provider)
}

// NewManagerCopier selects a provider's dedicated native manager implementation
// before falling back to the exact-size streaming adapter for path-safe
// providers that have no portable server-side copy operation.
func NewManagerCopier(providerType string, provider ManagerProvider) (ManagerCopier, bool) {
	return defaultProviderCatalogue.newManagerCopier(providerType, provider)
}

// ManagerUsesImmutableParent reports whether providerType uses immutable
// parent IDs for manager items instead of deriving parent folders from display paths.
func ManagerUsesImmutableParent(providerType string) bool {
	entry, ok := defaultProviderCatalogue.lookup(providerType)
	return ok && !entry.ManagerPathMutation && entry.ManagerRootNativeID != ""
}

// ManagerCapabilitiesFor returns static capabilities after applying runtime
// platform restrictions. It returns false for unknown providers.
func ManagerCapabilitiesFor(providerType string) ManagerCapabilities {
	return defaultProviderCatalogue.managerCapabilitiesFor(providerType)
}

// ProviderSupportsResourceType reports whether providerType supports the given resourceType
// bidirectionally (as both source and target).
func ProviderSupportsResourceType(providerType, resourceType string) bool {
	return defaultProviderCatalogue.providerSupportsResourceType(providerType, resourceType)
}

// ProviderSupportsSourceResourceType reports whether providerType supports reading
// the given resourceType as a migration source.
func ProviderSupportsSourceResourceType(providerType, resourceType string) bool {
	return defaultProviderCatalogue.providerSupportsSourceResourceType(providerType, resourceType)
}

// ProviderSupportsTargetResourceType reports whether providerType supports writing
// the given resourceType as a migration target.
func ProviderSupportsTargetResourceType(providerType, resourceType string) bool {
	return defaultProviderCatalogue.providerSupportsTargetResourceType(providerType, resourceType)
}

// IsMailProvider reports whether providerType is a mailbox provider (supports "mails").
func IsMailProvider(providerType string) bool {
	return ProviderSupportsSourceResourceType(providerType, "mails")
}

// ProviderSupportsMailExportTarget reports whether providerType is a file
// storage provider that can receive exported .eml files in folders.
// Virtual providers (such as Immich) and providers that reject .eml files
// return false.
func ProviderSupportsMailExportTarget(providerType string) bool {
	if IsMailProvider(providerType) {
		return false
	}
	if !ProviderSupportsJob(providerType, JobKindMigration) {
		return false
	}
	if !ProviderSupportsTargetResourceType(providerType, "files") {
		return false
	}
	if IsVirtualProvider(providerType) {
		return false
	}
	return TargetAcceptsFile(providerType, "message.eml")
}

// ProviderSupportsMailMigrationTarget reports whether providerType can be the
// target of a mail migration (either another mailbox or a mail-export file
// storage target).
func ProviderSupportsMailMigrationTarget(providerType string) bool {
	return ProviderSupportsTargetResourceType(providerType, "mails") ||
		ProviderSupportsMailExportTarget(providerType)
}

// IsVirtualProvider reports whether providerType uses virtual item references rather than filesystem paths.
func IsVirtualProvider(providerType string) bool {
	return defaultProviderCatalogue.isVirtualProvider(providerType)
}

// NameRulesFor returns the filename and path rules for providerType.
// For unknown providers, it returns DefaultNameRules() and false.
func NameRulesFor(providerType string) (NameRules, bool) {
	return defaultProviderCatalogue.nameRulesFor(providerType)
}

// JobSupportFor returns which background job types providerType supports.
func JobSupportFor(providerType string) JobSupport {
	return defaultProviderCatalogue.jobSupportFor(providerType)
}

// DailyLimitsFor returns the documented daily transfer limits for providerType.
// Providers without known daily limits return the zero DailyTransferLimits.
func DailyLimitsFor(providerType string) DailyTransferLimits {
	entry, ok := defaultProviderCatalogue.lookup(providerType)
	if !ok {
		return DailyTransferLimits{}
	}
	return entry.DailyLimits
}

// EstimateDailyTransferDays estimates how many days a transfer of totalBytes
// from sourceProvider to targetProvider will take under known daily provider
// limits. It returns (0, false) when neither endpoint has a known daily limit
// for its direction. When a limit applies and totalBytes > 0, it rounds up to
// whole days (minimum 1 day).
func EstimateDailyTransferDays(sourceProvider, targetProvider string, totalBytes int64) (int, bool) {
	srcLimit := DailyLimitsFor(sourceProvider).DownloadBytesPerDay
	tgtLimit := DailyLimitsFor(targetProvider).UploadBytesPerDay

	var bottleneck int64
	switch {
	case srcLimit > 0 && tgtLimit > 0:
		bottleneck = min(srcLimit, tgtLimit)
	case srcLimit > 0:
		bottleneck = srcLimit
	case tgtLimit > 0:
		bottleneck = tgtLimit
	default:
		return 0, false
	}
	if totalBytes <= 0 {
		return 0, true
	}
	days := (totalBytes + bottleneck - 1) / bottleneck
	return int(days), true
}

// ProviderSupportsJob reports whether providerType can be used for kind.
func ProviderSupportsJob(providerType string, kind JobKind) bool {
	return defaultProviderCatalogue.providerSupportsJob(providerType, kind)
}

// ProviderSupportsTargetConflictStrategy reports whether providerType accepts
// strategy when acting as a migration target.
func ProviderSupportsTargetConflictStrategy(providerType, strategy string) bool {
	return defaultProviderCatalogue.providerSupportsTargetConflictStrategy(providerType, strategy)
}

// TargetAcceptsFile reports whether providerType accepts a file with the given
// name as a migration target.
func TargetAcceptsFile(providerType, name string) bool {
	return defaultProviderCatalogue.targetAcceptsFile(providerType, name)
}

// TargetVerifiesByResourceID reports whether uploads to providerType must
// persist and verify against a provider-assigned target resource ID instead of
// a destination path.
func TargetVerifiesByResourceID(providerType string) bool {
	return defaultProviderCatalogue.targetVerifiesByResourceID(providerType)
}

// ValidateProviderURL verifies that a provider which needs a host actually has a
// URL with a non-empty host, and that no URL carries credentials
// (ErrURLContainsCredentials). Unknown providers are rejected; callers that report
// them with their own error code check IsValidProvider first. It is called at profile create/update and at
// migration start so a host-based provider with a blank URL is rejected up front
// with a clean error code instead of failing cryptically deep inside indexing
// (where the raw Go error would otherwise leak to the client). The SSRF egress
// policy itself is still enforced later inside NewProvider.
func ValidateProviderURL(providerType, urlStr string) error {
	return defaultProviderCatalogue.validateProviderURL(providerType, urlStr)
}

func NewProvider(ctx context.Context, providerType, urlStr, username, password string, opts ...ProviderOption) (StorageProvider, error) {
	return defaultProviderCatalogue.newProvider(ctx, providerType, urlStr, username, password, opts...)
}
