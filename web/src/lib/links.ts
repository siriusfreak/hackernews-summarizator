/** Построение внутренних маршрутов. Компоненты не собирают пути вручную. */

export const digestsPath = '/digests';
export const storiesPath = '/stories';

export function digestPath(slug: string): string {
  return `/digests/${encodeURIComponent(slug)}`;
}

export function storyPath(story: { source: string; externalId: string }): string {
  return `/stories/${encodeURIComponent(story.source)}/${encodeURIComponent(story.externalId)}`;
}

/** Где обсуждают материал: подпись к его ссылке на обсуждение. */
const discussionPlaces: Record<string, string> = {
  hackernews: 'Hacker News',
  lobsters: 'Lobsters',
  lemmy: 'Lemmy',
  hfpapers: 'Hugging Face',
};

export function discussionPlace(source: string): string | undefined {
  return discussionPlaces[source];
}

/** Ссылка на ленту материалов с уже применённым фильтром по тегу. */
export function storiesWithTagPath(tag: string): string {
  const params = new URLSearchParams({ tag });
  return `${storiesPath}?${params.toString()}`;
}

/**
 * Внешние ссылки приходят из данных, которые сгенерировала модель, поэтому
 * схему проверяем: `javascript:` в href — это исполнение скрипта по клику.
 * Возвращает undefined для всего, что не http(s) — такую ссылку не рендерим.
 */
export function safeExternalUrl(raw: string | null | undefined): string | undefined {
  if (!raw) return undefined;
  try {
    const url = new URL(raw, window.location.origin);
    return url.protocol === 'http:' || url.protocol === 'https:' ? url.href : undefined;
  } catch {
    return undefined;
  }
}
