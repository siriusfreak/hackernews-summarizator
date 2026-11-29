import { Link, useParams } from 'react-router-dom';
import { fetchStory } from '../api';
import { PlainText } from '../components/PlainText';
import { ResearchBlock } from '../components/ResearchBlock';
import { ErrorState, Loading } from '../components/States';
import { StoryMeta } from '../components/StoryRow';
import { TagLinks } from '../components/Tags';
import { discussionPlace, storiesPath, safeExternalUrl } from '../lib/links';
import { useAsync } from '../lib/useAsync';
import { useDocumentTitle } from '../lib/useDocumentTitle';
import { NotFoundPage } from './NotFoundPage';

export function StoryPage() {
  const { source = '', externalId = '' } = useParams<{
    source: string;
    externalId: string;
  }>();

  const { data, error, loading, retry } = useAsync(
    (signal) => fetchStory(source, externalId, signal),
    [source, externalId],
  );

  useDocumentTitle(data?.title ?? null);

  if (loading) return <Loading label="Загружаем материал…" />;

  if (error?.isNotFound) {
    return (
      <NotFoundPage
        title="Материал не найден"
        message="Возможно, ссылка устарела или материал был удалён."
      />
    );
  }

  if (error) return <ErrorState error={error} onRetry={retry} />;
  if (!data) return null;

  return (
    <article className="article">
      <p className="eyebrow">
        <Link to={storiesPath}>Материалы</Link>
      </p>
      <h1 className="article__title">{data.title}</h1>

      <StoryMeta story={data} />

      <p className="story-links">
        {data.articleUrl && (
          <a
            className="button button--primary"
            href={safeExternalUrl(data.articleUrl)}
            rel="noreferrer"
          >
            Читать оригинал ↗
          </a>
        )}
        {data.discussUrl && (
          <a
            className="button"
            href={safeExternalUrl(data.discussUrl)}
            rel="noreferrer"
          >
            {discussionPlace(data.source) ? `Обсуждение на ${discussionPlace(data.source)}` : 'Обсуждение'} ↗
          </a>
        )}
      </p>

      <TagLinks tags={data.tags} />

      {data.tldr && <p className="story-tldr">{data.tldr}</p>}

      <PlainText text={stripLeadingTldr(data.summary, data.tldr)} />

      {/* key: у другого материала своя заявка — состояние блока с нуля. */}
      <ResearchBlock key={data.id} story={data} />
    </article>
  );
}

/**
 * Саммари начинается с той же фразы, что и tldr (строка «TL;DR: …»), поэтому
 * при показе полного текста первую строку убираем — иначе она дублируется.
 */
function stripLeadingTldr(summary: string, tldr: string): string {
  if (!tldr) return summary;
  const lines = summary.split('\n');
  const first = lines[0]?.trim() ?? '';
  const normalized = first.replace(/^TL;DR\s*[:—-]*\s*/i, '').trim();
  if (normalized && normalized === tldr.trim()) {
    return lines.slice(1).join('\n').trimStart();
  }
  return summary;
}
