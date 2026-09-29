import { useEffect } from 'react';

const SITE_NAME = 'HN Digest';

/** Ставит заголовок вкладки; null — пока данные не загрузились. */
export function useDocumentTitle(title: string | null): void {
  useEffect(() => {
    document.title = title ? `${title} — ${SITE_NAME}` : SITE_NAME;
    return () => {
      document.title = SITE_NAME;
    };
  }, [title]);
}
