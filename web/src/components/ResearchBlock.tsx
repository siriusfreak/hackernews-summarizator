import { useEffect, useRef, useState } from 'react';
import { Link } from 'react-router-dom';
import {
  ApiError,
  fetchStory,
  requestResearch,
  type ResearchStatus,
  type StoryDetail,
  type StoryResearch,
} from '../api';
import { digestPath } from '../lib/links';

/**
 * Раз в 20 секунд: разбор готовится 10–15 минут, чаще спрашивать незачем,
 * а реже — человек дольше смотрит на готовый разбор, не зная о нём.
 */
const POLL_MS = 20_000;

const LIMIT_MESSAGE = 'На сегодня лимит разборов исчерпан — попробуйте завтра.';

function isInProgress(status: ResearchStatus | undefined): boolean {
  return status === 'queued' || status === 'running';
}

/**
 * Блок «Разбор и подкаст» на странице материала: заказать разбор, следить,
 * пока он готовится, и перейти к готовому. Пока заявка в работе, блок сам
 * опрашивает материал; опрос останавливается, когда разбор готов (или не
 * получился), когда разборы выключены на сервере и когда страница закрыта.
 *
 * Рендерится с key материала, поэтому при переходе к другому материалу
 * состояние начинается заново.
 */
export function ResearchBlock({ story }: { story: StoryDetail }) {
  const { source, externalId } = story;
  const [research, setResearch] = useState<StoryResearch | null>(story.research);
  /**
   * Включены ли разборы на сервере. Обновляется при каждом опросе: если их
   * выключили, пока страница открыта, заявку никто не возьмёт в работу, и
   * обещать разбор «через 10–15 минут» и опрашивать дальше незачем.
   */
  const [enabled, setEnabled] = useState(story.researchEnabled);
  const [submitting, setSubmitting] = useState(false);
  /** Ответ на нажатие, который не меняет состояние заявки (лимит, сбой). */
  const [notice, setNotice] = useState<string | null>(null);

  const status = research?.status;
  const polling = enabled && isInProgress(status);
  /** Разбор был, но его статью удалили: его можно заказать заново. */
  const deleted = status === 'done' && !research?.digestSlug;

  useEffect(() => {
    if (!polling) return;
    const controller = new AbortController();
    let timer: number | undefined;

    // Цепочка setTimeout, а не setInterval: медленный ответ не наложится
    // на следующий запрос.
    const tick = () => {
      fetchStory(source, externalId, controller.signal)
        .then((fresh) => {
          if (controller.signal.aborted) return;
          setEnabled(fresh.researchEnabled);
          // Заявки не удаляются, поэтому null у заявки в работе — это
          // сбой её чтения на сервере (см. researchFor в
          // internal/web/server.go), а не «разбор не заказывали»: оставляем
          // прежнее состояние и спрашиваем снова на следующем шаге.
          if (fresh.research) setResearch(fresh.research);
        })
        .catch(() => {
          /* временный сбой сети — спросим на следующем шаге */
        })
        .finally(() => {
          if (!controller.signal.aborted) timer = window.setTimeout(tick, POLL_MS);
        });
    };
    timer = window.setTimeout(tick, POLL_MS);

    return () => {
      controller.abort();
      window.clearTimeout(timer);
    };
  }, [polling, source, externalId]);

  // Заявка, отправленная перед уходом со страницы, не должна потом менять
  // состояние размонтированного блока.
  const submitRef = useRef<AbortController | null>(null);
  useEffect(() => () => submitRef.current?.abort(), []);

  if (!enabled && !research) return null;

  const order = async () => {
    const retrying = status === 'failed';
    submitRef.current?.abort();
    const controller = new AbortController();
    submitRef.current = controller;

    setSubmitting(true);
    setNotice(null);
    try {
      const fresh = await requestResearch(source, externalId, controller.signal);
      setResearch(fresh);
      if (retrying && fresh.status === 'failed') {
        // Сервер перезапускает неудачный разбор не раньше чем через час.
        setNotice('Повторить пока нельзя — попробуйте через час.');
      }
    } catch (error) {
      if (controller.signal.aborted) return;
      if (error instanceof ApiError && error.status === 429) {
        setNotice(LIMIT_MESSAGE);
      } else if (error instanceof ApiError) {
        setNotice(error.message);
      } else {
        setNotice('Не получилось отправить заявку — попробуйте ещё раз.');
      }
    } finally {
      if (!controller.signal.aborted) setSubmitting(false);
    }
  };

  return (
    <section className="research" aria-labelledby="research-title">
      <h2 className="research__title" id="research-title">
        Разбор и подкаст
      </h2>

      <div className="research__body" aria-live="polite">
        {!research && (
          <>
            <p className="research__text">
              Подробный разбор истории с контекстом и доводами из обсуждения, плюс
              аудиоверсия. Займёт 10–15 минут.
            </p>
            <div className="research__actions">
              <button
                type="button"
                className="button button--primary"
                onClick={order}
                disabled={submitting}
              >
                {submitting ? 'Отправляем…' : 'Сделать разбор и подкаст'}
              </button>
            </div>
          </>
        )}

        {research && isInProgress(research.status) && enabled && (
          <>
            <p className="research__status">
              <span className="research__spinner" aria-hidden="true" />
              Готовим разбор…
            </p>
            <p className="research__text">
              Обычно это 10–15 минут. Страница обновится сама, когда он будет готов.
            </p>
          </>
        )}

        {research && isInProgress(research.status) && !enabled && (
          <p className="research__text">Разборы сейчас выключены — заявка подождёт.</p>
        )}

        {research?.status === 'done' && research.digestSlug && (
          <>
            <p className="research__text">Разбор готов.</p>
            <div className="research__actions">
              <Link className="button button--primary" to={digestPath(research.digestSlug)}>
                Читать разбор →
              </Link>
            </div>
          </>
        )}

        {deleted && (
          <>
            <p className="research__text">Разбор был, но его статью убрали.</p>
            {enabled && (
              <div className="research__actions">
                <button
                  type="button"
                  className="button"
                  onClick={order}
                  disabled={submitting}
                >
                  {submitting ? 'Отправляем…' : 'Сделать разбор заново'}
                </button>
              </div>
            )}
          </>
        )}

        {research?.status === 'failed' && (
          <>
            <p className="research__text">Не получилось подготовить разбор.</p>
            {enabled && (
              <div className="research__actions">
                <button
                  type="button"
                  className="button"
                  onClick={order}
                  disabled={submitting}
                >
                  {submitting ? 'Отправляем…' : 'Попробовать ещё раз'}
                </button>
              </div>
            )}
          </>
        )}

        {notice && <p className="research__notice">{notice}</p>}
      </div>
    </section>
  );
}
