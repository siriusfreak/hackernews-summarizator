import { NavLink, Link } from 'react-router-dom';
import { digestsPath, storiesPath } from '../lib/links';
import { useTheme } from '../theme';

function navClass({ isActive }: { isActive: boolean }): string {
  return isActive ? 'nav-link nav-link--active' : 'nav-link';
}

export function Header() {
  const { theme, toggle } = useTheme();
  const isDark = theme === 'dark';

  return (
    <header className="site-header">
      <div className="site-header__inner">
        <Link to="/" className="site-title">
          HN&nbsp;Digest
        </Link>

        <nav className="site-nav" aria-label="Основная навигация">
          <NavLink to={digestsPath} className={navClass}>
            Дайджесты
          </NavLink>
          <NavLink to={storiesPath} className={navClass}>
            Материалы
          </NavLink>
        </nav>

        <button
          type="button"
          className="theme-toggle"
          onClick={toggle}
          aria-pressed={isDark}
          title={isDark ? 'Включить светлую тему' : 'Включить тёмную тему'}
        >
          <span aria-hidden="true">{isDark ? '☀' : '☾'}</span>
          <span className="visually-hidden">
            {isDark ? 'Включить светлую тему' : 'Включить тёмную тему'}
          </span>
        </button>
      </div>
    </header>
  );
}
