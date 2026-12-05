import { formatNumber } from '../lib/format';

interface Props {
  total: number;
  limit: number;
  offset: number;
  onChange: (offset: number) => void;
}

export function Pagination({ total, limit, offset, onChange }: Props) {
  const pageCount = Math.max(1, Math.ceil(total / limit));
  const page = Math.floor(offset / limit) + 1;

  const hasPrev = offset > 0;
  const hasNext = offset + limit < total;

  if (total <= limit) return null;

  return (
    <nav className="pagination" aria-label="Постраничная навигация">
      <button
        type="button"
        className="button"
        disabled={!hasPrev}
        onClick={() => onChange(Math.max(0, offset - limit))}
      >
        ← Назад
      </button>

      <span className="pagination__status" aria-live="polite">
        Страница {formatNumber(Math.min(page, pageCount))} из {formatNumber(pageCount)}
      </span>

      <button
        type="button"
        className="button"
        disabled={!hasNext}
        onClick={() => onChange(offset + limit)}
      >
        Вперёд →
      </button>
    </nav>
  );
}
