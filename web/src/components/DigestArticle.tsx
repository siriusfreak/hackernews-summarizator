import { safeExternalUrl } from '../lib/links';
import type { Digest } from '../api';
import { formatDateTime, formatPeriod, machineDate } from '../lib/format';
import { PlainText } from './PlainText';
import { PodcastPlayer } from './PodcastPlayer';

/** Тело дайджеста: дата, период, подкаст, текст и список источников. */
export function DigestArticle({ digest }: { digest: Digest }) {
  return (
    <>
      <p className="article-meta">
        <time dateTime={machineDate(digest.publishedAt)}>
          {formatDateTime(digest.publishedAt)}
        </time>
        {digest.periodStart && digest.periodEnd && (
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
