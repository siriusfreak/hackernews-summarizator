import type { DigestPodcast } from '../api';
import { formatDuration, formatFileSize } from '../lib/format';

/**
 * Аудиоверсия выпуска. preload="none": большинство приходит читать, и
 * страница не должна тянуть мегабайты mp3 до нажатия play — особенно с
 * телефона. Перемотка работает через Range-запросы к /podcasts/.
 */
export function PodcastPlayer({ podcast }: { podcast: DigestPodcast }) {
  const duration = formatDuration(podcast.durationSec);
  const size = formatFileSize(podcast.sizeBytes);

  return (
    <section className="podcast" aria-label="Подкаст">
      <div className="podcast__head">
        <p className="podcast__title">
          {/* Пробел стоит в тексте, а не только отступом из CSS. Без него
              скринридер, копирование и режим чтения получают «Подкаст14 мин». */}
          Подкаст
          {duration && (
            <>
              {' '}
              <span className="podcast__duration">{duration}</span>
            </>
          )}
        </p>
        <a className="podcast__download" href={podcast.url} download>
          Скачать mp3
          {size && <span className="podcast__size"> · {size}</span>}
        </a>
      </div>
      {/* key: при переходе к соседнему выпуску плеер создаётся заново,
          а не доигрывает старый файл. */}
      <audio
        key={podcast.url}
        className="podcast__audio"
        controls
        preload="none"
        src={podcast.url}
      >
        <a href={podcast.url} download>
          Скачать mp3
        </a>
      </audio>
    </section>
  );
}
