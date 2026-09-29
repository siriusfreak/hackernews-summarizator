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

const numberFormat = new Intl.NumberFormat('ru-RU');

export function formatNumber(n: number): string {
  return numberFormat.format(n);
}
