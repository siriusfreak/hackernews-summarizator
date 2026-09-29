import { Link } from 'react-router-dom';
import { digestsPath, storiesPath } from '../lib/links';
import { useDocumentTitle } from '../lib/useDocumentTitle';

interface Props {
  title?: string;
  message?: string;
}

export function NotFoundPage({
  title = 'Страница не найдена',
  message = 'Такой страницы нет. Возможно, ссылка устарела.',
}: Props) {
  useDocumentTitle(title);

  return (
    <div className="not-found">
      <p className="not-found__code">404</p>
      <h1 className="not-found__title">{title}</h1>
      <p className="not-found__message">{message}</p>
      <p className="not-found__links">
        <Link to="/">На главную</Link>
        <span aria-hidden="true" className="dot">
          ·
        </span>
        <Link to={digestsPath}>Дайджесты</Link>
        <span aria-hidden="true" className="dot">
          ·
        </span>
        <Link to={storiesPath}>Материалы</Link>
      </p>
    </div>
  );
}
