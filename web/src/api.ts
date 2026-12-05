/**
 * Единственный слой доступа к бэкенду. Компоненты не собирают URL сами —
 * они вызывают функции из этого модуля.
 * Контракт описан в web/API.md.
 */

const API_PREFIX = '/api';

/** Ошибка обращения к API. status === 0 означает сетевой сбой. */
export class ApiError extends Error {
  readonly status: number;
  readonly url: string;

  constructor(message: string, status: number, url: string) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.url = url;
  }

  get isNotFound(): boolean {
    return this.status === 404;
  }
}

/* ------------------------------------------------------------------ */
/* Типы контракта                                                      */
/* ------------------------------------------------------------------ */

export interface Page<T> {
  items: T[];
  total: number;
}

export interface DigestListItem {
  id: number;
  slug: string;
  title: string;
  publishedAt: string;
  periodStart: string;
  periodEnd: string;
  preview: string;
}

export interface DigestSource {
  title: string;
  url: string;
}

export interface DigestLink {
  slug: string;
  title: string;
}

/** Аудиоверсия выпуска: диалог двух ведущих по тексту дайджеста. */
export interface DigestPodcast {
  /** Путь на том же origin: /podcasts/<file>.mp3 (поддерживает Range). */
  url: string;
  durationSec: number;
  sizeBytes: number;
}

/**
 * daily — обзор дня; story — разбор одного материала (заказывается кнопкой
 * на странице материала или под постом в Telegram).
 */
export type DigestKind = 'daily' | 'story';

/** Материал, которому посвящён разбор (kind === 'story'). */
export interface DigestStoryRef {
  source: string;
  externalId: string;
  /** Пустая строка, если материал не нашёлся — ссылка всё равно рабочая. */
  title: string;
}

export interface Digest {
  id: number;
  slug: string;
  /** Нет в ответах старого сервера — тогда это обзор дня. */
  kind?: DigestKind;
  title: string;
  publishedAt: string;
  periodStart: string;
  periodEnd: string;
  /** Обычный текст, не markdown. См. компонент PlainText. */
  article: string;
  sources: DigestSource[];
  /** Более старый дайджест либо null. */
  prev: DigestLink | null;
  /** Более новый дайджест либо null. */
  next: DigestLink | null;
  /** Подкаст по выпуску; null, пока он не готов (или его не будет). */
  podcast: DigestPodcast | null;
  /** Для разбора — его материал; для обзора дня null. */
  story?: DigestStoryRef | null;
}

export interface Story {
  id: string;
  source: string;
  externalId: string;
  title: string;
  articleUrl: string;
  discussUrl: string;
  tldr: string;
  /** Обычный текст, не markdown. См. компонент PlainText. */
  summary: string;
  tags: string[];
  score: number;
  numComments: number;
  publishedAt: string;
}

export type ResearchStatus = 'queued' | 'running' | 'done' | 'failed';

/** Заявка на разбор материала: одна на материал, сколько бы её ни заказывали. */
export interface StoryResearch {
  status: ResearchStatus;
  /** Slug статьи-разбора (/digests/{slug}); пустая строка, пока не готово. */
  digestSlug: string;
  requestedAt: string;
}

/** GET /api/stories/{source}/{externalId}: материал и состояние его разбора. */
export interface StoryDetail extends Story {
  /** null — разбор не заказывали (или разборы выключены). */
  research: StoryResearch | null;
  /** false — разборы на сервере выключены, кнопку не показываем. */
  researchEnabled: boolean;
}

export interface TagCount {
  tag: string;
  count: number;
}

export interface TagList {
  items: TagCount[];
}

/* ------------------------------------------------------------------ */
/* Внутренняя механика                                                 */
/* ------------------------------------------------------------------ */

type QueryValue = string | number | undefined | null;

function buildUrl(path: string, query?: Record<string, QueryValue>): string {
  const search = new URLSearchParams();
  if (query) {
    for (const [key, value] of Object.entries(query)) {
      if (value === undefined || value === null || value === '') continue;
      search.set(key, String(value));
    }
  }
  const qs = search.toString();
  return `${API_PREFIX}${path}${qs ? `?${qs}` : ''}`;
}

function isAbort(error: unknown): boolean {
  return error instanceof DOMException && error.name === 'AbortError';
}

async function request<T>(
  url: string,
  signal?: AbortSignal,
  method: 'GET' | 'POST' = 'GET',
): Promise<T> {
  let response: Response;
  try {
    response = await fetch(url, {
      method,
      signal,
      headers: { Accept: 'application/json' },
    });
  } catch (error) {
    if (isAbort(error)) throw error;
    throw new ApiError('Не удалось связаться с сервером', 0, url);
  }

  if (!response.ok) {
    let message = `Сервер ответил ошибкой (${response.status})`;
    try {
      const body: unknown = await response.json();
      if (
        body &&
        typeof body === 'object' &&
        'error' in body &&
        typeof (body as { error: unknown }).error === 'string' &&
        (body as { error: string }).error !== ''
      ) {
        message = (body as { error: string }).error;
      }
    } catch {
      /* тело не JSON — оставляем сообщение по умолчанию */
    }
    throw new ApiError(message, response.status, url);
  }

  try {
    return (await response.json()) as T;
  } catch {
    throw new ApiError('Сервер вернул некорректный JSON', response.status, url);
  }
}

/* ------------------------------------------------------------------ */
/* Публичные хелперы — по одному на эндпоинт из API.md                 */
/* ------------------------------------------------------------------ */

export interface PageParams {
  limit?: number;
  offset?: number;
}

/** GET /api/digests?limit&offset */
export function fetchDigests(
  params: PageParams = {},
  signal?: AbortSignal,
): Promise<Page<DigestListItem>> {
  return request<Page<DigestListItem>>(
    buildUrl('/digests', { limit: params.limit, offset: params.offset }),
    signal,
  );
}

/** GET /api/digests/{slug} */
export function fetchDigest(slug: string, signal?: AbortSignal): Promise<Digest> {
  return request<Digest>(buildUrl(`/digests/${encodeURIComponent(slug)}`), signal);
}

export interface StoryQuery extends PageParams {
  tag?: string;
  q?: string;
}

/** GET /api/stories?limit&offset&tag&q */
export function fetchStories(
  params: StoryQuery = {},
  signal?: AbortSignal,
): Promise<Page<Story>> {
  return request<Page<Story>>(
    buildUrl('/stories', {
      limit: params.limit,
      offset: params.offset,
      tag: params.tag,
      q: params.q,
    }),
    signal,
  );
}

function storyUrl(source: string, externalId: string, suffix = ''): string {
  return buildUrl(
    `/stories/${encodeURIComponent(source)}/${encodeURIComponent(externalId)}${suffix}`,
  );
}

/** GET /api/stories/{source}/{externalId} */
export function fetchStory(
  source: string,
  externalId: string,
  signal?: AbortSignal,
): Promise<StoryDetail> {
  return request<StoryDetail>(storyUrl(source, externalId), signal);
}

/**
 * POST /api/stories/{source}/{externalId}/research — заказать разбор.
 * 202 (заявка принята) и 200 (уже есть) отдают одно и то же: текущую заявку.
 * Отказы приходят ApiError: 429 — дневной лимит, 404 — нет материала,
 * 503 — разборы выключены.
 */
export async function requestResearch(
  source: string,
  externalId: string,
  signal?: AbortSignal,
): Promise<StoryResearch> {
  const body = await request<{ research: StoryResearch }>(
    storyUrl(source, externalId, '/research'),
    signal,
    'POST',
  );
  return body.research;
}

/** GET /api/tags?limit */
export function fetchTags(limit = 40, signal?: AbortSignal): Promise<TagList> {
  return request<TagList>(buildUrl('/tags', { limit }), signal);
}
