/** Форматирование дат и чисел на русском языке. */

const dateParts = new Intl.DateTimeFormat('ru-RU', {
  day: 'numeric',
  month: 'long',
  year: 'numeric',
});

const timeParts = new Intl.DateTimeFormat('ru-RU', {
  hour: '2-digit',
  minute: '2-digit',
});

function parse(iso: string): Date | null {
  const date = new Date(iso);
  return Number.isNaN(date.getTime()) ? null : date;
}

/** "1 августа 2026" — без хвостового "г." */
function formatDay(date: Date): string {
  const parts = dateParts.formatToParts(date);
  // ru-RU добавляет литерал " г." после года — отбрасываем хвостовые литералы.
  while (parts.length > 0 && parts[parts.length - 1]!.type === 'literal') {
    parts.pop();
  }
  return parts.map((part) => part.value).join('');
}

/** "1 августа 2026, 20:00" */
export function formatDateTime(iso: string): string {
  const date = parse(iso);
  if (!date) return '';
  return `${formatDay(date)}, ${timeParts.format(date)}`;
}

/** "1 августа 2026" */
export function formatDate(iso: string): string {
  const date = parse(iso);
  if (!date) return '';
  return formatDay(date);
}

/** "1 августа 2026 — 2 августа 2026" */
export function formatPeriod(startIso: string, endIso: string): string {
  const start = formatDate(startIso);
  const end = formatDate(endIso);
  if (!start || !end) return start || end;
  if (start === end) return start;
  return `${start} — ${end}`;
}

/** Машиночитаемое значение для атрибута <time dateTime>. */
export function machineDate(iso: string): string | undefined {
  return parse(iso) ? iso : undefined;
}

const pluralRules = new Intl.PluralRules('ru-RU');

/** plural(5, 'комментарий', 'комментария', 'комментариев') → "комментариев" */
export function plural(n: number, one: string, few: string, many: string): string {
  switch (pluralRules.select(n)) {
    case 'one':
      return one;
    case 'few':
      return few;
    default:
      return many;
  }
}

/**
 * "13 мин", "1 ч 5 мин". Минуты округляются: выпуск на 12:40 — это "13 мин".
 * Пустая строка, если длительность неизвестна.
 */
export function formatDuration(totalSec: number): string {
  if (!Number.isFinite(totalSec) || totalSec <= 0) return '';
  const minutes = Math.max(1, Math.round(totalSec / 60));
  if (minutes < 60) return `${minutes} мин`;
  const hours = Math.floor(minutes / 60);
  const rest = minutes % 60;
  return rest === 0 ? `${hours} ч` : `${hours} ч ${rest} мин`;
}

const sizeFormat = new Intl.NumberFormat('ru-RU', { maximumFractionDigits: 1 });

/** "7,2 МБ" / "640 КБ"; пустая строка, если размер неизвестен. */
export function formatFileSize(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '';
  const mb = bytes / (1024 * 1024);
  if (mb >= 1) return `${sizeFormat.format(mb)} МБ`;
  return `${Math.max(1, Math.round(bytes / 1024))} КБ`;
}

const numberFormat = new Intl.NumberFormat('ru-RU');

export function formatNumber(n: number): string {
  return numberFormat.format(n);
}
