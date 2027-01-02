package jobrules

import (
	"time"

	"backend/internal/storage"
)

// Migration holds the settings of a new migration.
type Migration struct {
	Source, Target     Endpoint
	Paths              []string
	Calendars          []string
	Contacts           []string
	Mails              []string
	MailFolderMapping  map[string]string
	ConflictStrategy   string
	TargetDir          string
	Threads            int
	BandwidthLimitMbps int
	// ScheduledTime is an RFC 3339 time, or empty to start immediately.
	ScheduledTime string
}

// NewMigration validates a new migration and returns it with defaults applied,
// together with its parsed start time. The time is zero if the migration starts
// immediately.
func NewMigration(m Migration, now time.Time) (Migration, time.Time, error) {
	fail := func(err error) (Migration, time.Time, error) { return Migration{}, time.Time{}, err }

	if err := checkProviders(m.Source, m.Target, storage.JobKindMigration, ErrProviderUnsupported); err != nil {
		return fail(err)
	}
	sourceIsMail := storage.IsMailProvider(m.Source.Provider)
	targetIsMail := storage.IsMailProvider(m.Target.Provider)

	if sourceIsMail {
		if !storage.ProviderSupportsMailMigrationTarget(m.Target.Provider) {
			return fail(ErrInvalidResourceType)
		}
		if len(m.Paths) > 0 || len(m.Calendars) > 0 || len(m.Contacts) > 0 {
			return fail(ErrInvalidResourceType)
		}
	} else {
		if targetIsMail || len(m.Mails) > 0 || len(m.MailFolderMapping) > 0 {
			return fail(ErrInvalidResourceType)
		}
	}

	if len(m.Paths) == 0 && len(m.Calendars) == 0 && len(m.Contacts) == 0 && len(m.Mails) == 0 {
		return fail(ErrNoSourcePaths)
	}
	if err := checkRefreshTokens(m.Source, m.Target); err != nil {
		return fail(err)
	}
	if len(m.Calendars) > 0 && !supportsResource(m.Source, m.Target, "calendars") {
		return fail(ErrInvalidResourceType)
	}
	if len(m.Contacts) > 0 && !supportsResource(m.Source, m.Target, "contacts") {
		return fail(ErrInvalidResourceType)
	}
	if len(m.Mails) > 0 && !(storage.ProviderSupportsSourceResourceType(m.Source.Provider, "mails") && storage.ProviderSupportsMailMigrationTarget(m.Target.Provider)) {
		return fail(ErrInvalidResourceType)
	}
	if len(m.MailFolderMapping) > 0 {
		normalized := make(map[string]string, len(m.MailFolderMapping))
		for src, tgt := range m.MailFolderMapping {
			if err := storage.ValidateMailFolderPath(src); err != nil {
				return fail(ErrMailFolderMappingInvalid)
			}
			if err := storage.ValidateMailFolderPath(tgt); err != nil {
				return fail(ErrMailFolderMappingInvalid)
			}
			normalized[storage.NormalizeMailFolderPath(src)] = storage.NormalizeMailFolderPath(tgt)
		}
		m.MailFolderMapping = normalized
	}

	var err error
	if m.ConflictStrategy, err = ConflictStrategyOrDefault(m.ConflictStrategy, "SKIP"); err != nil {
		return fail(err)
	}
	if sourceIsMail && m.ConflictStrategy != "SKIP" {
		return fail(ErrMailConflictStrategy)
	}
	// The strategy controls writes at the target, so a provider with restricted
	// target strategies stays a valid source with any of them.
	if !storage.ProviderSupportsTargetConflictStrategy(m.Target.Provider, m.ConflictStrategy) {
		if targetIsMail {
			return fail(ErrMailConflictStrategy)
		}
		return fail(ErrImmichConflictStrategy)
	}
	m.TargetDir = orDefault(m.TargetDir, defaultTargetDir)
	if sourceIsMail {
		m.Threads = orDefault(m.Threads, defaultMailThreads)
		if err = CheckThreads(m.Threads); err != nil {
			return fail(err)
		}
	} else if m.Threads, err = ThreadsOrDefault(m.Threads); err != nil {
		return fail(err)
	}
	if err := CheckBandwidth(m.BandwidthLimitMbps); err != nil {
		return fail(err)
	}

	if m.ScheduledTime == "" {
		return m, time.Time{}, nil
	}
	startAt, err := time.Parse(time.RFC3339, m.ScheduledTime)
	if err != nil {
		return fail(ErrInvalidScheduledTime)
	}
	if startAt.Before(now) {
		return fail(ErrScheduledTimePast)
	}
	return m, startAt, nil
}

func supportsResource(source, target Endpoint, resourceType string) bool {
	return storage.ProviderSupportsSourceResourceType(source.Provider, resourceType) &&
		storage.ProviderSupportsTargetResourceType(target.Provider, resourceType)
}
