import { Link } from 'react-router-dom';
import { safeExternalUrl, storyPath } from '../lib/links';
import type { Digest } from '../api';
import { formatDateTime, formatPeriod, machineDate } from '../lib/format';
import { PlainText } from './PlainText';
import { PodcastPlayer } from './PodcastPlayer';

/**
 * Тело дайджеста: дата, период (у разбора — его материал), подкаст, текст и
 * список источников.
 */
export function DigestArticle({ digest }: { digest: Digest }) {
  const isStory = digest.kind === 'story';
  return (
    <>
      <p className="article-meta">
        <time dateTime={machineDate(digest.publishedAt)}>
          {formatDateTime(digest.publishedAt)}
        </time>
        {isStory && digest.story?.title && (
          <>
            <span aria-hidden="true" className="dot">
              ·
            </span>
            <span>
              разбор материала{' '}
              <Link to={storyPath(digest.story)}>«{digest.story.title}»</Link>
            </span>
          </>
        )}
        {!isStory && digest.periodStart && digest.periodEnd && (
          <>
            <span aria-hidden="true" className="dot">
              ·
            </span>
            <span>период: {formatPeriod(digest.periodStart, digest.periodEnd)}</span>
          </>
        )}
      </p>

      {digest.podcast && <PodcastPlayer podcast={digest.podcast} />}

      <PlainText text={digest.article} />

      {digest.sources.length > 0 && (
        <section className="sources">
          <h2 className="sources__title">Источники</h2>
          <ol className="sources__list">
            {digest.sources.map((source, index) => (
              <li key={`${source.url}-${index}`}>
                <a href={safeExternalUrl(source.url)} rel="noreferrer">
                  {source.title || source.url}
                </a>
              </li>
            ))}
          </ol>
        </section>
      )}
    </>
  );
}
