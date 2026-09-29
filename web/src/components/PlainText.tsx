import { Fragment, type ReactNode } from 'react';

/**
 * Рендер простого текста из полей `article` и `summary`.
 * Это НЕ markdown, поэтому никакого dangerouslySetInnerHTML.
 *
 * Правила:
 *   "## …"              → <h2>
 *   подряд "- " / "* "  → <ul><li>…</li></ul>
 *   пустая строка       → разделитель блоков
 *   всё остальное       → <p>
 *
 * Внутри текста встречаются голые URL (секция «Ссылки по теме»). Telegram
 * подсвечивает их сам, браузер — нет, поэтому превращаем их в <a> здесь.
 */

type Block =
  | { kind: 'heading'; text: string }
  | { kind: 'list'; items: string[] }
  | { kind: 'paragraph'; text: string };

const HEADING_PREFIX = '## ';
const BULLET_PREFIXES = ['- ', '* ', '• ', '– '];

/** Хвостовая пунктуация не входит в адрес: «…/page.» или «(…/page)». */
const URL_RE = /https?:\/\/[^\s<>"'`]+/g;
const TRAILING_PUNCT = /[.,;:!?)»"'\]]+$/;

export function parsePlainText(text: string): Block[] {
  const blocks: Block[] = [];
  const lines = text.replace(/\r\n?/g, '\n').split('\n');

  let bullets: string[] = [];

  const flushBullets = () => {
    if (bullets.length > 0) {
      blocks.push({ kind: 'list', items: bullets });
      bullets = [];
    }
  };

  for (const rawLine of lines) {
    const line = rawLine.trimEnd();

    if (line.trim() === '') {
      // Пустая строка разделяет блоки: закрываем начатый список.
      flushBullets();
      continue;
    }

    if (line.startsWith(HEADING_PREFIX)) {
      flushBullets();
      const heading = line.slice(HEADING_PREFIX.length).trim();
      if (heading !== '') blocks.push({ kind: 'heading', text: heading });
      continue;
    }

    const bullet = BULLET_PREFIXES.find((prefix) => line.startsWith(prefix));
    if (bullet) {
      bullets.push(line.slice(bullet.length).trim());
      continue;
    }

    flushBullets();
    blocks.push({ kind: 'paragraph', text: line.trim() });
  }

  flushBullets();
  return blocks;
}

/** Разбивает строку на текст и кликабельные ссылки. */
export function linkify(text: string): ReactNode[] {
  const out: ReactNode[] = [];
  let last = 0;

  for (const match of text.matchAll(URL_RE)) {
    const raw = match[0];
    const start = match.index ?? 0;

    const url = raw.replace(TRAILING_PUNCT, '');
    if (start > last) out.push(text.slice(last, start));

    out.push(
      <a key={`${start}-${url}`} href={url} rel="noreferrer">
        {url}
      </a>,
    );

    // Отрезанную пунктуацию возвращаем в текст, чтобы не потерять её.
    const trimmed = raw.slice(url.length);
    if (trimmed) out.push(trimmed);
    last = start + raw.length;
  }

  if (last < text.length) out.push(text.slice(last));
  return out.length > 0 ? out : [text];
}

export function PlainText({ text, className }: { text: string; className?: string }) {
  const blocks = parsePlainText(text ?? '');

  if (blocks.length === 0) return null;

  return (
    <div className={className ? `prose ${className}` : 'prose'}>
      {blocks.map((block, index) => (
        <Fragment key={index}>
          {block.kind === 'heading' && <h2>{block.text}</h2>}
          {block.kind === 'paragraph' && <p>{linkify(block.text)}</p>}
          {block.kind === 'list' && (
            <ul>
              {block.items.map((item, itemIndex) => (
                <li key={itemIndex}>{linkify(item)}</li>
              ))}
            </ul>
          )}
        </Fragment>
      ))}
    </div>
  );
}
