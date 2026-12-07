import type React from 'react';
import { ArrowPathIcon, PauseIcon, PlayIcon } from '../icons';

export interface PauseResumeIconButtonProps {
  toggleAction: 'resume' | 'pause' | null;
  loading: boolean;
  disabled?: boolean;
  pauseLabel: string;
  resumeLabel: string;
  onClick: (e: React.MouseEvent<HTMLButtonElement>) => void;
}

export function PauseResumeIconButton({
  toggleAction,
  loading,
  disabled = false,
  pauseLabel,
  resumeLabel,
  onClick,
}: PauseResumeIconButtonProps) {
  const isPaused = toggleAction === 'resume';
  const label = isPaused ? resumeLabel : pauseLabel;
  return (
    <button
      type="button"
      onClick={onClick}
      disabled={disabled || toggleAction === null}
      className="ui-button-secondary p-2 hover:bg-[var(--color-bg-tertiary)] disabled:opacity-30"
      aria-label={label}
      title={label}
    >
      {loading
        ? <ArrowPathIcon className="size-4 animate-spin" aria-hidden="true" />
        : isPaused
          ? <PlayIcon className="size-4" aria-hidden="true" />
          : <PauseIcon className="size-4" aria-hidden="true" />}
    </button>
  );
}
