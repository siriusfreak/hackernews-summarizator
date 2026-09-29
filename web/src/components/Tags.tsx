import { Link } from 'react-router-dom';
import { storiesWithTagPath } from '../lib/links';

/** Теги материала — ссылки на ленту, отфильтрованную по тегу. */
export function TagLinks({ tags }: { tags: string[] }) {
  if (!tags || tags.length === 0) return null;
  return (
    <ul className="tag-list">
      {tags.map((tag) => (
        <li key={tag}>
          <Link className="tag" to={storiesWithTagPath(tag)}>
            {tag}
          </Link>
        </li>
      ))}
    </ul>
  );
}
