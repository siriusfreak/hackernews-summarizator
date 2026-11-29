import { Link } from 'react-router-dom';
import type { Story } from '../api';
import { formatDateTime, formatNumber, machineDate, plural } from '../lib/format';
import { discussionPlace, storyPath } from '../lib/links';
import { TagLinks } from './Tags';

export function StoryMeta({ story }: { story: Story }) {
  // Ссылку, присланную боту, пост блога или релиз нигде не обсуждали: ни
  // баллов, ни комментариев у них нет, и «0 баллов · 0 комментариев»
  // читалось бы как провал.
  const place = story.discussUrl ? discussionPlace(story.source) : undefined;
  return (
    <p className="story-meta">
      {place && (
        <>
          <span title={`Рейтинг на ${place}`}>
            {formatNumber(story.score)} {plural(story.score, 'балл', 'балла', 'баллов')}
          </span>
          <span aria-hidden="true" className="dot">
            ·
          </span>
          <span>
            {formatNumber(story.numComments)}{' '}
            {plural(story.numComments, 'комментарий', 'комментария', 'комментариев')}
          </span>
          <span aria-hidden="true" className="dot">
            ·
          </span>
        </>
      )}
      <time dateTime={machineDate(story.publishedAt)}>{formatDateTime(story.publishedAt)}</time>
    </p>
  );
}

export function StoryRow({ story }: { story: Story }) {
  return (
    <article className="story-row">
      <h3 className="story-row__title">
        <Link to={storyPath(story)}>{story.title}</Link>
      </h3>
      {story.tldr && <p className="story-row__tldr">{story.tldr}</p>}
      <TagLinks tags={story.tags} />
      <StoryMeta story={story} />
    </article>
  );
}
