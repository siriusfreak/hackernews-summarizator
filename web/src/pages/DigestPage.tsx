import { Link, useParams } from 'react-router-dom';
import { fetchDigest } from '../api';
import { DigestArticle } from '../components/DigestArticle';
import { ErrorState, Loading } from '../components/States';
import { digestPath, digestsPath, storyPath } from '../lib/links';
import { useAsync } from '../lib/useAsync';
import { useDocumentTitle } from '../lib/useDocumentTitle';
import { NotFoundPage } from './NotFoundPage';

export function DigestPage() {
  const { slug = '' } = useParams<{ slug: string }>();

  const { data, error, loading, retry } = useAsync(
    (signal) => fetchDigest(slug, signal),
    [slug],
  );

  useDocumentTitle(data?.title ?? null);

  if (loading) return <Loading label="Загружаем дайджест…" />;

  if (error?.isNotFound) {
    return (
      <NotFoundPage
        title="Дайджест не найден"
        message="Возможно, ссылка устарела или выпуск был удалён."
      />
    );
  }

  if (error) return <ErrorState error={error} onRetry={retry} />;
  if (!data) return null;

  // Разбор одного материала живёт вне ленты выпусков: ведёт назад к своему
  // материалу, а соседних выпусков у него нет.
  if (data.kind === 'story') {
    return (
      <article className="article">
        <p className="eyebrow">
          {data.story ? (
            <Link to={storyPath(data.story)}>← Материал</Link>
          ) : (
            'Разбор'
          )}
        </p>
        <h1 className="article__title">{data.title}</h1>

        <DigestArticle digest={data} />
      </article>
    );
  }

  return (
    <article className="article">
      <p className="eyebrow">
        <Link to={digestsPath}>Дайджесты</Link>
      </p>
      <h1 className="article__title">{data.title}</h1>

      <DigestArticle digest={data} />

      <nav className="prev-next" aria-label="Соседние выпуски">
        <div className="prev-next__side">
          {data.prev && (
            <Link to={digestPath(data.prev.slug)} className="prev-next__link">
              <span className="prev-next__label">← Предыдущий выпуск</span>
              <span className="prev-next__title">{data.prev.title}</span>
            </Link>
          )}
        </div>
        <div className="prev-next__side prev-next__side--right">
          {data.next && (
            <Link to={digestPath(data.next.slug)} className="prev-next__link">
              <span className="prev-next__label">Следующий выпуск →</span>
              <span className="prev-next__title">{data.next.title}</span>
            </Link>
          )}
        </div>
      </nav>
    </article>
  );
}
