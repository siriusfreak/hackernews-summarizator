import { Link } from 'react-router-dom';
import { fetchDigest, fetchDigests, fetchStories, type Digest, type Story } from '../api';
import { DigestArticle } from '../components/DigestArticle';
import { StoryRow } from '../components/StoryRow';
import { EmptyState, ErrorState, Loading } from '../components/States';
import { digestPath, digestsPath, storiesPath } from '../lib/links';
import { useAsync } from '../lib/useAsync';
import { useDocumentTitle } from '../lib/useDocumentTitle';

interface HomeData {
  digest: Digest | null;
  stories: Story[];
}

async function loadHome(signal: AbortSignal): Promise<HomeData> {
  const page = await fetchDigests({ limit: 1, offset: 0 }, signal);
  const latest = page.items[0] ?? null;

  const [digest, stories] = await Promise.all([
    latest ? fetchDigest(latest.slug, signal) : Promise.resolve(null),
    fetchStories({ limit: 10, offset: 0 }, signal),
  ]);

  return { digest, stories: stories.items };
}

export function HomePage() {
  const { data, error, loading, retry } = useAsync(loadHome, []);
  useDocumentTitle(data?.digest ? data.digest.title : null);

  if (loading) return <Loading label="Загружаем свежий дайджест…" />;
  if (error) return <ErrorState error={error} onRetry={retry} />;
  if (!data) return null;

  const { digest, stories } = data;

  return (
    <div className="home">
      <section className="article article--home">
        {digest ? (
          <>
            <p className="eyebrow">Свежий дайджест</p>
            <h1 className="article__title">
              <Link to={digestPath(digest.slug)} className="plain-link">
                {digest.title}
              </Link>
            </h1>
            <DigestArticle digest={digest} />
            <p className="article__footer-link">
              <Link to={digestsPath}>Все дайджесты →</Link>
            </p>
          </>
        ) : (
          <EmptyState>Дайджестов пока нет — загляните позже.</EmptyState>
        )}
      </section>

      <section className="latest">
        <div className="section-head">
          <h2 className="section-head__title">Свежие материалы</h2>
          <Link to={storiesPath} className="section-head__link">
            Все материалы →
          </Link>
        </div>

        {stories.length === 0 ? (
          <EmptyState>Материалов пока нет.</EmptyState>
        ) : (
          <div className="story-list">
            {stories.map((story) => (
              <StoryRow key={story.id} story={story} />
            ))}
          </div>
        )}
      </section>
    </div>
  );
}
