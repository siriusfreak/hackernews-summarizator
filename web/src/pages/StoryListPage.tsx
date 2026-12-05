import { useEffect, useState, type FormEvent } from 'react';
import { useSearchParams } from 'react-router-dom';
import { fetchStories } from '../api';
import { Pagination } from '../components/Pagination';
import { StoryRow } from '../components/StoryRow';
import { EmptyState, ErrorState, Loading } from '../components/States';
import { TagFilter } from '../components/TagFilter';
import { formatNumber } from '../lib/format';
import { useAsync } from '../lib/useAsync';
import { useDocumentTitle } from '../lib/useDocumentTitle';

const PAGE_SIZE = 20;

function readOffset(params: URLSearchParams): number {
  const raw = Number.parseInt(params.get('offset') ?? '0', 10);
  if (!Number.isFinite(raw) || raw < 0) return 0;
  return raw;
}

export function StoryListPage() {
  useDocumentTitle('Материалы');

  // Источник правды по фильтрам — query string, а не локальный стейт.
  const [searchParams, setSearchParams] = useSearchParams();
  const q = searchParams.get('q') ?? '';
  const tag = searchParams.get('tag');
  const offset = readOffset(searchParams);

  // Поле ввода — контролируемое, но синхронизируется с URL (кнопка «назад», перезагрузка).
  const [queryInput, setQueryInput] = useState(q);
  useEffect(() => setQueryInput(q), [q]);

  const { data, error, loading, retry } = useAsync(
    (signal) =>
      fetchStories(
        { limit: PAGE_SIZE, offset, tag: tag ?? undefined, q: q || undefined },
        signal,
      ),
    [offset, tag, q],
  );

  /** Любое изменение фильтра сбрасывает страницу на первую. */
  const updateParams = (patch: Record<string, string | null>, resetOffset = true) => {
    const params = new URLSearchParams(searchParams);
    for (const [key, value] of Object.entries(patch)) {
      if (value === null || value === '') params.delete(key);
      else params.set(key, value);
    }
    if (resetOffset) params.delete('offset');
    setSearchParams(params);
  };

  const onSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    updateParams({ q: queryInput.trim() || null });
  };

  const setOffset = (next: number) => {
    updateParams({ offset: next <= 0 ? null : String(next) }, false);
    window.scrollTo({ top: 0 });
  };

  const hasFilters = q !== '' || tag !== null;

  return (
    <div className="page">
      <header className="page-head">
        <h1 className="page-head__title">Материалы</h1>
        {data && (
          <p className="page-head__subtitle">
            {hasFilters ? 'Найдено' : 'Всего'}: {formatNumber(data.total)}
          </p>
        )}
      </header>

      <form className="search" role="search" onSubmit={onSubmit}>
        <label className="visually-hidden" htmlFor="story-search">
          Поиск по материалам
        </label>
        <input
          id="story-search"
          className="search__input"
          type="search"
          name="q"
          value={queryInput}
          placeholder="Поиск по заголовку и тексту…"
          autoComplete="off"
          onChange={(event) => setQueryInput(event.target.value)}
        />
        <button type="submit" className="button button--primary">
          Найти
        </button>
        {hasFilters && (
          <button
            type="button"
            className="button"
            onClick={() => {
              setQueryInput('');
              updateParams({ q: null, tag: null });
            }}
          >
            Сбросить
          </button>
        )}
      </form>

      <TagFilter active={tag} onSelect={(next) => updateParams({ tag: next })} />

      {loading && <Loading label="Загружаем материалы…" />}
      {error && <ErrorState error={error} onRetry={retry} />}

      {data && data.items.length === 0 && (
        <EmptyState>
          {hasFilters
            ? 'По вашему запросу ничего не нашлось. Попробуйте изменить фильтры.'
            : 'Материалов пока нет.'}
        </EmptyState>
      )}

      {data && data.items.length > 0 && (
        <>
          <div className="story-list">
            {data.items.map((story) => (
              <StoryRow key={story.id} story={story} />
            ))}
          </div>

          <Pagination
            total={data.total}
            limit={PAGE_SIZE}
            offset={offset}
            onChange={setOffset}
          />
        </>
      )}
    </div>
  );
}
