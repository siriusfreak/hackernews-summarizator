import { fetchTags } from '../api';
import { formatNumber } from '../lib/format';
import { useAsync } from '../lib/useAsync';

interface Props {
  /** Активный тег из query string, либо null. */
  active: string | null;
  /** Переключение тега: null снимает фильтр. */
  onSelect: (tag: string | null) => void;
}

export function TagFilter({ active, onSelect }: Props) {
  const { data, error, loading } = useAsync((signal) => fetchTags(40, signal), []);

  if (loading) {
    return <p className="tag-filter__status">Загружаем теги…</p>;
  }

  if (error) {
    return <p className="tag-filter__status">Теги недоступны: {error.message}</p>;
  }

  const tags = data?.items ?? [];
  // Активный тег может не попасть в топ-40 — показываем его отдельно.
  const hasActive = active !== null && tags.some((item) => item.tag === active);

  if (tags.length === 0 && !active) return null;

  return (
    <div className="tag-filter">
      <div className="tag-filter__head">
        <span className="tag-filter__label">Теги</span>
        {active !== null && (
          <button type="button" className="link-button" onClick={() => onSelect(null)}>
            Сбросить фильтр
          </button>
        )}
      </div>

      <ul className="tag-list tag-list--filter">
        {active !== null && !hasActive && (
          <li>
            <button type="button" className="tag tag--active" onClick={() => onSelect(null)}>
              {active}
            </button>
          </li>
        )}
        {tags.map((item) => {
          const isActive = item.tag === active;
          return (
            <li key={item.tag}>
              <button
                type="button"
                className={isActive ? 'tag tag--active' : 'tag'}
                aria-pressed={isActive}
                onClick={() => onSelect(isActive ? null : item.tag)}
              >
                {item.tag}
                <span className="tag__count">{formatNumber(item.count)}</span>
              </button>
            </li>
          );
        })}
      </ul>
    </div>
  );
}
