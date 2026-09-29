import type { ReactNode } from 'react';
import type { ApiError } from '../api';

export function Loading({ label = 'Загружаем…' }: { label?: string }) {
  return (
    <div className="state state--loading" role="status" aria-live="polite">
      {label}
    </div>
  );
}

export function ErrorState({
  error,
  onRetry,
}: {
  error: ApiError;
  onRetry?: () => void;
}) {
  return (
    <div className="state state--error" role="alert">
      <p className="state__title">Не удалось загрузить данные</p>
      <p className="state__message">{error.message}</p>
      {onRetry && (
        <button type="button" className="button" onClick={onRetry}>
          Попробовать снова
        </button>
      )}
    </div>
  );
}

export function EmptyState({ children }: { children: ReactNode }) {
  return <div className="state state--empty">{children}</div>;
}
