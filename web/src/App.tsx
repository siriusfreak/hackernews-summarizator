import { useEffect } from 'react';
import { Route, Routes, useLocation } from 'react-router-dom';
import { Header } from './components/Header';
import { DigestListPage } from './pages/DigestListPage';
import { DigestPage } from './pages/DigestPage';
import { HomePage } from './pages/HomePage';
import { NotFoundPage } from './pages/NotFoundPage';
import { StoryListPage } from './pages/StoryListPage';
import { StoryPage } from './pages/StoryPage';

/** При переходе на новый путь возвращаем прокрутку наверх. */
function ScrollToTop() {
  const { pathname } = useLocation();
  useEffect(() => {
    window.scrollTo({ top: 0 });
  }, [pathname]);
  return null;
}

export function App() {
  return (
    <>
      <ScrollToTop />
      <Header />
      <main className="site-main">
        <div className="container">
          <Routes>
            <Route path="/" element={<HomePage />} />
            <Route path="/digests" element={<DigestListPage />} />
            <Route path="/digests/:slug" element={<DigestPage />} />
            <Route path="/stories" element={<StoryListPage />} />
            <Route path="/stories/:source/:externalId" element={<StoryPage />} />
            <Route path="*" element={<NotFoundPage />} />
          </Routes>
        </div>
      </main>
      <footer className="site-footer">
        <div className="container">
          <p>HN Digest — технические новости Hacker News на русском языке.</p>
        </div>
      </footer>
    </>
  );
}
