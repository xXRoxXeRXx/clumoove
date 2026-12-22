import React from 'react';
import { useTranslation } from 'react-i18next';
import { Button } from '../Button';

export interface ProfileSelectProps {
  idPrefix: string;
  profiles: { id: string; name: string; provider: string }[];
  selectedId: string;
  onSelect: (id: string) => void;
  onClear: () => void;
}

export const ProfileSelect: React.FC<ProfileSelectProps> = ({
  idPrefix,
  profiles,
  selectedId,
  onSelect,
  onClear,
}) => {
  const { t } = useTranslation();
  if (profiles.length === 0) return null;

  return (
    <div className="space-y-1.5">
      <label htmlFor={`connection-profile-${idPrefix}`} className="ui-field-label">
        {t('settings.connections.useProfile')}
      </label>
      <div className="flex gap-2">
        <select
          id={`connection-profile-${idPrefix}`}
          value={selectedId}
          onChange={(e) => {
            onSelect(e.target.value);
          }}
          className="ui-input flex-1 px-3 py-2 text-xs font-sans"
        >
          <option value="">—</option>
          {profiles.map((p) => (
            <option key={p.id} value={p.id}>
              {p.name}
            </option>
          ))}
        </select>
        {selectedId && (
          <Button variant="secondary" size="sm" onClick={onClear}>
            {t('common.clear')}
          </Button>
        )}
      </div>
    </div>
  );
};
