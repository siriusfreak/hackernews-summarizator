import { Link, useSearchParams } from 'react-router-dom';
import { fetchDigests } from '../api';
import { Pagination } from '../components/Pagination';
import { EmptyState, ErrorState, Loading } from '../components/States';
import { formatDateTime, formatNumber, machineDate } from '../lib/format';
import { digestPath } from '../lib/links';
import { useAsync } from '../lib/useAsync';
import { useDocumentTitle } from '../lib/useDocumentTitle';

const PAGE_SIZE = 10;

function readOffset(params: URLSearchParams): number {
  const raw = Number.parseInt(params.get('offset') ?? '0', 10);
  if (!Number.isFinite(raw) || raw < 0) return 0;
  return raw;
}

export function DigestListPage() {
  useDocumentTitle('Дайджесты');
  const [searchParams, setSearchParams] = useSearchParams();
  const offset = readOffset(searchParams);

  const { data, error, loading, retry } = useAsync(
    (signal) => fetchDigests({ limit: PAGE_SIZE, offset }, signal),
    [offset],
  );

  const setOffset = (next: number) => {
    const params = new URLSearchParams(searchParams);
    if (next <= 0) params.delete('offset');
    else params.set('offset', String(next));
    setSearchParams(params);
    window.scrollTo({ top: 0 });
  };

  return (
    <div className="page">
      <header className="page-head">
        <h1 className="page-head__title">Дайджесты</h1>
        {data && (
          <p className="page-head__subtitle">Всего выпусков: {formatNumber(data.total)}</p>
        )}
      </header>

      {loading && <Loading label="Загружаем дайджесты…" />}
      {error && <ErrorState error={error} onRetry={retry} />}

      {data && data.items.length === 0 && <EmptyState>Дайджестов пока нет.</EmptyState>}

      {data && data.items.length > 0 && (
        <>
          <div className="digest-list">
            {data.items.map((digest) => (
              <article key={digest.id} className="digest-card">
                <h2 className="digest-card__title">
                  <Link to={digestPath(digest.slug)}>{digest.title}</Link>
                </h2>
                <p className="digest-card__date">
                  <time dateTime={machineDate(digest.publishedAt)}>
                    {formatDateTime(digest.publishedAt)}
                  </time>
                </p>
                {digest.preview && <p className="digest-card__preview">{digest.preview}</p>}
              </article>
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
