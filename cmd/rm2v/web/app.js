'use strict';

// Web Manga Studio: a client of /api/v1. Everything that comes from the API or
// the user reaches the page as text (textContent, setAttribute), never as markup.

const API = '/api/v1';
const POLL_MS = 1000;
const MAX_POLL_FAILURES = 30;

const KINDS = { generate: 'Генерация главы', regen: 'Перегенерация панели', 'edit-balloon': 'Правка текста' };
const STATUSES = { queued: 'в очереди', running: 'выполняется', succeeded: 'готово', failed: 'ошибка', canceled: 'отменена' };
const STAGES = { queued: 'ожидание', running: 'работает пайплайн', exporting: 'запись файлов', done: 'завершено' };
const CHAPTER_STATUSES = { uploaded: 'загружена', drawn: 'отрисована' };
const BALLOONS = { speech: 'реплика', thought: 'мысль', shout: 'крик', whisper: 'шёпот', narration: 'рассказчик' };
const STORYBOARDERS = {
  'claude-cli': 'Claude CLI ($0 по подписке)', anthropic: 'Anthropic API', fake: 'Заглушка (fake, тест)',
};
const TRAITS = {
  hair: 'Волосы', eyes: 'Глаза', outfit: 'Одежда', build: 'Телосложение', marks: 'Приметы', notes: 'Заметки', tags: 'Теги',
};
const HINTS = {
  rights_required: 'Нужно явно указать права на исходник.',
  job_active: 'У этой главы уже есть активная джоба, дождитесь её конца.',
  chapter_edited: 'В главе есть ручные правки. Чтобы нарисовать её заново, отметьте «Отбросить ручные правки панелей».',
  chapter_not_drawn: 'Глава ещё не отрисована.',
  budget_exceeded: 'Не хватило бюджета. Увеличьте его и повторите: оплаченное возьмётся из кэша.',
  settings_changed: 'Настройки сервиса изменились после генерации. Нарисуйте главу заново.',
  already_exists: 'Проект с таким ID уже есть.',
  unsupported_format: 'Поддерживаются файлы .txt, .docx и .epub.',
  payload_too_large: 'Файл слишком большой для сервиса.',
  interrupted: 'Сервис остановили во время работы. Запустите джобу ещё раз.',
};
const RIGHTS_MISSING = 'Выберите основание прав: без него исходник нельзя обработать.';

const state = {
  storyboarder: '', // the default of the service, empty until it is known
  projects: [],
  project: null, // with its chapters
  chapterId: '',
  pages: [],
  panels: null, // null: not drawn
  panelsError: '',
  bible: null,
  canonLog: [],
  bibleError: '',
  jobs: [],
  jobsError: '',
  job: null, // shown in the strip
  jobKey: '', // what the strip says now, see renderJob
  poller: null, // AbortController of the followed job
  submitting: false,
  loading: false, // the selected chapter is being read
  formSource: '', // the chapter data behind the generation form, see syncGenerateForm
  formFilled: '', // what the form had when it was last filled or sent
  tab: 'reader',
  layout: 'grid',
  version: Date.now(), // of the page pictures, for the browser cache
  drafts: new Map(), // unsaved texts and seeds of the editor, by draftKey, see draft
  view: 0, // grows with every selection: an older answer is dropped
  opening: 0, // grows with every request to select: only the last one is obeyed
};

const $ = (id) => document.getElementById(id);

/** Creates an element. Children are nodes or plain text. */
function el(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  for (const [name, value] of Object.entries(attrs)) {
    if (value === undefined || value === null || value === false) continue;
    node.setAttribute(name, value === true ? '' : String(value));
  }
  node.append(...children.filter((c) => c !== null && c !== undefined));
  return node;
}

function button(label, attrs, action) {
  const node = el('button', { type: 'button', ...attrs }, label);
  node.addEventListener('click', action);
  return node;
}

function emptyState(title, text) {
  return el('div', { class: 'empty tab-empty' }, el('h3', {}, title), el('p', {}, text));
}

// ---------- API ----------

class ApiError extends Error {
  constructor(status, code, message) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

async function api(path, options = {}) {
  let res;
  try {
    res = await fetch(API + path, { cache: 'no-store', ...options });
  } catch (err) {
    if (err.name === 'AbortError') throw err;
    throw new ApiError(0, 'network', 'Сервис не отвечает. Проверьте, что rm2v serve запущен.');
  }
  let body = null;
  try {
    body = await res.json();
  } catch (err) {
    if (err.name === 'AbortError') throw err;
  }
  if (!res.ok) {
    const e = (body && body.error) || {};
    throw new ApiError(res.status, e.code || 'http', e.message || `Ответ ${res.status}`);
  }
  if (body === null) throw new ApiError(res.status, 'http', 'Ответ сервиса не читается.');
  return body;
}

function postJSON(path, body) {
  return api(path, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
}

const projectPath = (id = state.project.id) => `/projects/${encodeURIComponent(id)}`;
const chapterPath = () => `${projectPath()}/chapters/${encodeURIComponent(state.chapterId)}`;
const pageURL = (n) => `${API}${chapterPath()}/pages/${n}?v=${state.version}`;

function explain(code, message) {
  const hint = HINTS[code];
  return hint ? `${hint} (${message})` : message;
}

const errorText = (err) => (err instanceof ApiError ? explain(err.code, err.message) : `Ошибка интерфейса: ${err.message}`);

function notify(err) {
  $('notice-text').textContent = typeof err === 'string' ? err : errorText(err);
  $('notice').hidden = false;
}

function clearNotice() {
  $('notice').hidden = true;
}

/** Shows a message in a form, or hides it if there is none. */
function formError(form, message, field) {
  const node = form.querySelector('.form-error');
  node.textContent = message || '';
  node.hidden = !message;
  if (message && field) field.focus();
}

// ---------- Data ----------

const chapter = () => (state.project ? state.project.chapters.find((c) => c.id === state.chapterId) : undefined);
const isFinal = (job) => ['succeeded', 'failed', 'canceled'].includes(job.status);
const isBusy = () => state.submitting || state.loading || state.poller !== null;

/** Reads who can write the storyboard. A choice of the user stays while it is offered. */
async function loadConfig() {
  const { storyboarder, storyboarders } = await api('/config');
  const select = $('storyboarder-select');
  const chosen = select.value === state.storyboarder ? storyboarder : select.value;
  state.storyboarder = storyboarder;
  select.replaceChildren(...storyboarders.map((name) => {
    const option = document.createElement('option');
    option.value = name;
    option.textContent = STORYBOARDERS[name] || name;
    return option;
  }));
  select.value = storyboarders.includes(chosen) ? chosen : storyboarder;
  select.disabled = false;
}

async function loadProjects() {
  state.projects = (await api('/projects')).projects || [];
  renderProjects();
}

/** Reads the project, its characters and their history. */
async function fetchProject(id) {
  const [project, bible, log] = await Promise.all([
    api(projectPath(id)),
    settle(api(`${projectPath(id)}/bible`)),
    settle(api(`${projectPath(id)}/bible/log`)),
  ]);
  return { project, bible, log };
}

function setProject({ project, bible, log }) {
  state.project = project;
  state.bible = bible.value || null;
  state.canonLog = (log.value && log.value.canon_log) || [];
  const failed = [bible.error, log.error].find((err) => err && err.status !== 404);
  state.bibleError = failed ? errorText(failed) : '';
}

/** Reads the pages and panels of the chapter. False: another one was selected. */
async function loadChapter(view) {
  if (!state.chapterId) return view === state.view;
  const [pages, panels] = await Promise.all([
    settle(api(`${chapterPath()}/pages`)),
    settle(api(`${chapterPath()}/panels`)),
  ]);
  if (view !== state.view) return false;
  if (pages.error) notify(pages.error);
  state.pages = (pages.value && pages.value.pages) || [];
  state.panels = panels.value || null;
  state.panelsError = panels.error && panels.error.code !== 'chapter_not_drawn' ? errorText(panels.error) : '';
  return true;
}

async function loadJobs(view) {
  const whole = !state.chapterId || $('jobs-scope').value === 'project';
  const scope = $('jobs-scope').value;
  const got = await settle(api(`${whole ? projectPath() : chapterPath()}/jobs`));
  if (view !== state.view || scope !== $('jobs-scope').value) return false;
  state.jobs = (got.value && got.value.jobs) || [];
  state.jobsError = got.error ? errorText(got.error) : '';
  return true;
}

async function settle(promise) {
  try {
    return { value: await promise };
  } catch (error) {
    return { error };
  }
}

// ---------- Selection ----------

/** Opens a project. Until it is read, and if it cannot be, the old one works on. */
async function selectProject(id, chapterId = '') {
  const opening = ++state.opening;
  clearNotice();
  let loaded;
  try {
    loaded = await fetchProject(id);
  } catch (err) {
    if (opening === state.opening) notify(err);
    return;
  }
  if (opening !== state.opening) return;
  // No await from here to the new view, or the old job could end in between.
  stopPolling();
  setProject(loaded);
  const chapters = state.project.chapters;
  const known = chapters.find((c) => c.id === chapterId) || chapters[0];
  await selectChapter(known ? known.id : '');
}

async function selectChapter(id) {
  stopPolling();
  state.opening += 1;
  const view = ++state.view;
  // A job may have redrawn the pages while another chapter was open.
  state.version += 1;
  clearNotice();
  Object.assign(state, { chapterId: id, job: null, pages: [], panels: null, panelsError: '', jobs: [], jobsError: '' });
  if (!id) state.tab = state.tab === 'jobs' ? 'jobs' : 'bible';
  // What is known now may be out of date: nothing can be started until it is
  // read again.
  state.loading = true;
  fillGenerateForm();
  render();
  // Jobs come first here and in refresh: a job that ends after this answer is
  // still active in it, so it is followed and its result is read.
  await loadJobs(view);
  if (view !== state.view) return;
  const [loaded] = await Promise.all([settle(fetchProject(state.project.id)), loadChapter(view)]);
  if (view !== state.view) return;
  state.loading = false;
  if (loaded.error) notify(loaded.error);
  else setProject(loaded.value);
  syncGenerateForm();
  render();
  followActive();
}

/** Reads again what a finished job may have changed. */
async function refresh() {
  const view = state.view;
  try {
    await loadJobs(view);
    if (view !== state.view) return;
    const loaded = await fetchProject(state.project.id);
    if (view !== state.view) return;
    setProject(loaded);
    if (!(await loadChapter(view))) return;
  } catch (err) {
    if (view === state.view) notify(err);
    return;
  }
  syncGenerateForm();
  render();
  followActive();
}

function saveAddress() {
  const parts = state.project ? [state.project.id, state.chapterId, state.tab] : [];
  history.replaceState(null, '', parts.length ? `#${parts.map(encodeURIComponent).join('/')}` : '#');
}

function readAddress() {
  try {
    return location.hash.slice(1).split('/').map(decodeURIComponent);
  } catch {
    return [];
  }
}

// ---------- Jobs ----------

function stopPolling() {
  if (state.poller) state.poller.abort();
  state.poller = null;
}

/** Follows a job until it ends. Only one job is followed at a time. */
function follow(job) {
  stopPolling();
  const poller = new AbortController();
  state.poller = poller;
  state.job = job;
  renderJob();
  updateBusy();
  poll(job.job_id, poller);
}

/**
 * Follows the active job of the chapter, if there is one that is not followed:
 * somebody else, or this page before a reload, may have started it.
 */
function followActive() {
  if (state.poller) return;
  const active = state.jobs.find((j) => j.chapter === state.chapterId && !isFinal(j));
  if (active) follow(active);
}

async function poll(id, poller) {
  let failures = 0;
  for (;;) {
    await new Promise((resolve) => setTimeout(resolve, POLL_MS));
    if (poller.signal.aborted) return;
    let job;
    try {
      job = await api(`/jobs/${encodeURIComponent(id)}`, { signal: poller.signal });
      failures = 0;
    } catch (err) {
      if (poller.signal.aborted) return;
      failures += 1;
      if (err.status !== 404 && failures < MAX_POLL_FAILURES) continue;
      state.poller = null;
      state.job = null;
      renderJob();
      updateBusy();
      notify(err);
      return;
    }
    if (poller.signal.aborted) return;
    state.job = job;
    renderJob();
    if (!isFinal(job)) continue;
    state.poller = null;
    state.version += 1;
    if (job.kind === 'generate' && job.status === 'succeeded') {
      dropDrafts();
      $('generate-details').open = false;
    }
    // Also after a failure: the chapter may be saved although its export failed.
    await refresh();
    updateBusy();
    return;
  }
}

/** Sends a request that starts a job and follows it. */
async function startJob(path, body) {
  if (isBusy()) return;
  const view = state.view;
  const target = chapterPath();
  clearNotice();
  state.submitting = true;
  updateBusy();
  try {
    const job = await postJSON(`${target}/${path}`, body);
    if (path === 'generate') {
      dropDrafts(target);
      if (view === state.view) renderEditor();
    }
    if (view === state.view) follow(job);
  } finally {
    state.submitting = false;
    updateBusy();
  }
}

function updateBusy() {
  const ch = chapter();
  for (const node of document.querySelectorAll('[data-job-action]')) node.disabled = isBusy();
  if (!ch || !ch.format) $('generate-form').querySelector('[type=submit]').disabled = true;
}

const money = (n) => `$${Number(n || 0).toFixed(3)}`;

function when(iso) {
  const date = new Date(iso);
  return iso && !Number.isNaN(date.getTime()) ? date.toLocaleString('ru-RU') : '—';
}

function renderJob() {
  const box = $('job');
  const job = state.job;
  box.hidden = !job;
  if (!job) {
    state.jobKey = '';
    return;
  }
  const title = `${KINDS[job.kind] || job.kind}: ${STATUSES[job.status] || job.status}`;
  const facts = [
    `Этап: ${STAGES[job.stage] || job.stage}`,
    `Расход: ${money(job.spent_usd)} / ${money(job.limit_usd)}`,
    `Из кэша: ${job.cache_hits}`,
  ];
  const error = job.error ? `${job.error.code}: ${explain(job.error.code, job.error.message)}` : '';
  // The strip is a live region: made anew by every poll, it would be read out
  // every second.
  const key = JSON.stringify([job.status, title, facts, error]);
  if (key === state.jobKey) return;
  state.jobKey = key;
  box.className = `job ${job.status}`;
  box.replaceChildren(el('strong', {}, title), ...facts.map((fact) => el('span', {}, fact)));
  if (isFinal(job)) {
    box.append(button('Скрыть', { class: 'quiet' }, () => {
      state.job = null;
      renderJob();
    }));
  }
  if (error) box.append(el('p', { class: 'job-error' }, error));
}

/** Reads a positive budget, null if the field has something else. */
function budget(input) {
  const value = Number(input.value);
  return input.value.trim() !== '' && Number.isFinite(value) && value > 0 ? value : null;
}

// ---------- Rendering ----------

function render() {
  renderProjects();
  renderChapters();
  renderHead();
  renderJob();
  renderTabs();
  renderReader();
  renderEditor();
  renderBible();
  renderJobs();
  updateBusy();
  saveAddress();
}

function navItem(title, note, noteClass, current, action) {
  const label = el('span', { class: 'nav-title' }, title);
  const item = button(label, { 'aria-current': current ? 'true' : undefined }, action);
  item.append(el('span', { class: `nav-note ${noteClass}` }, note));
  return el('li', {}, item);
}

function renderProjects() {
  const current = state.project && state.project.id;
  const items = state.projects.map((p) => navItem(
    p.title || p.id, `глав: ${p.chapters.length}`, '', p.id === current, () => selectProject(p.id),
  ));
  $('projects').replaceChildren(...(items.length ? items : [el('li', { class: 'nav-empty' }, 'Проектов пока нет.')]));
}

function renderChapters() {
  $('chapters-section').hidden = !state.project;
  if (!state.project) return;
  const items = state.project.chapters.map((c) => navItem(
    `${c.index}. ${c.title || c.id}`, CHAPTER_STATUSES[c.status] || c.status, c.status === 'drawn' ? 'drawn' : '',
    c.id === state.chapterId, () => selectChapter(c.id),
  ));
  $('chapters').replaceChildren(...(items.length ? items : [el('li', { class: 'nav-empty' }, 'Глав пока нет, загрузите первую.')]));
}

function renderHead() {
  const ch = chapter();
  $('welcome').hidden = Boolean(state.project);
  $('workspace').hidden = !state.project;
  if (!state.project) return;
  $('crumb').textContent = ch ? `${state.project.title || state.project.id} / ${ch.id}` : state.project.id;
  $('work-title').textContent = ch ? ch.title || ch.id : state.project.title || state.project.id;
  const badge = $('work-status');
  badge.hidden = !ch;
  badge.className = `badge ${ch && ch.status === 'drawn' ? 'drawn' : ''}`;
  badge.textContent = ch ? CHAPTER_STATUSES[ch.status] || ch.status : '';
  $('generate-details').hidden = !ch;
}

/** The settings in the form that a drawn chapter has too. */
function formSettings() {
  const { manga_style: manga, reading_dir: dir, style } = $('generate-form').elements;
  return JSON.stringify([manga.value, dir.value, style.value]);
}

const formSource = (ch) => JSON.stringify([ch.status, ch.format, ch.drawn_with]);

/** Sets the form to how the chapter was drawn. Called once per selection. */
function fillGenerateForm() {
  const ch = chapter();
  const form = $('generate-form');
  formError(form, '');
  form.elements.discard_edits.checked = false;
  if (!ch) return;
  fillSettings(ch);
  $('generate-details').open = ch.status !== 'drawn' && Boolean(ch.format);
}

function fillSettings(ch) {
  const { elements } = $('generate-form');
  const drawn = ch.drawn_with || {};
  elements.manga_style.value = drawn.manga_style || 'bw_manga';
  elements.reading_dir.value = drawn.reading_dir || 'ltr';
  elements.style.value = drawn.style || '';
  state.formFilled = formSettings();
  state.formSource = formSource(ch);
  const hint = $('generate-hint');
  hint.hidden = Boolean(ch.format);
  hint.textContent = 'Главу нарисовал CLI, её исходника в сервисе нет. Перерисовать её целиком нельзя, но панели и тексты можно править.';
}

/**
 * Brings the form up to date when the chapter was read again and is another
 * one. Settings that the user has changed and not sent yet stay.
 */
function syncGenerateForm() {
  const ch = chapter();
  if (!ch || state.formSource === formSource(ch)) return;
  const [status] = JSON.parse(state.formSource);
  if (formSettings() !== state.formFilled) {
    state.formSource = formSource(ch);
    return;
  }
  fillSettings(ch);
  // The user may have opened the form of a drawn chapter: leave it open.
  if (status !== ch.status) $('generate-details').open = ch.status !== 'drawn' && Boolean(ch.format);
}

function renderTabs() {
  for (const tab of document.querySelectorAll('[role=tab]')) {
    const name = tab.dataset.tab;
    const selected = name === state.tab;
    tab.setAttribute('aria-selected', String(selected));
    tab.tabIndex = selected ? 0 : -1;
    tab.hidden = !state.chapterId && (name === 'reader' || name === 'editor');
    $(`panel-${name}`).hidden = !selected;
  }
}

function selectTab(name) {
  state.tab = name;
  renderTabs();
  saveAddress();
}

function setLayout(layout) {
  state.layout = layout;
  $('layout-select').value = layout;
  renderReader();
}

function readingDir() {
  const ch = chapter();
  return (state.panels && state.panels.reading_dir) || (ch && ch.drawn_with && ch.drawn_with.reading_dir) || 'ltr';
}

function pageImage(number) {
  return el('img', { src: pageURL(number), alt: `Страница ${number}`, loading: 'lazy' });
}

function renderReader() {
  for (const node of document.querySelectorAll('[data-layout]')) {
    node.setAttribute('aria-pressed', String(node.dataset.layout === state.layout));
  }
  const cbz = $('cbz');
  const box = $('reader');
  cbz.hidden = !state.pages.length;
  if (!state.pages.length) {
    const ch = chapter();
    box.replaceChildren(ch && ch.status === 'drawn'
      ? emptyState('Файлы страниц не найдены', 'Глава отрисована, но экспорта нет. Запустите генерацию ещё раз: готовое возьмётся из кэша.')
      : emptyState('Страниц пока нет', 'Откройте «Генерация главы», проверьте настройки и нажмите «Сгенерировать».'));
    return;
  }
  cbz.setAttribute('href', `${API}${chapterPath()}/chapter.cbz`);
  if (state.layout === 'webtoon') {
    box.replaceChildren(el('div', { class: 'pages-webtoon' }, ...state.pages.map((p) => pageImage(p.number))));
    return;
  }
  box.replaceChildren(el('div', { class: `pages-grid ${readingDir()}` }, ...state.pages.map((p) => (
    el('figure', {}, pageImage(p.number), el('figcaption', {}, String(p.number)))
  ))));
}

function characterName(id) {
  const found = state.bible && state.bible.characters.find((c) => c.id === id);
  return found ? found.name : id;
}

const draftKey = (id) => `${chapterPath()}#${id}`;

/** Forgets the drafts of a chapter: a new storyboard has other panels. */
function dropDrafts(path = chapterPath()) {
  for (const key of [...state.drafts.keys()]) {
    if (key.startsWith(`${path}#`)) state.drafts.delete(key);
  }
}

/**
 * Keeps what is typed in a field until the server has the same. A draft is
 * { panelId, base, text, sent }: it belongs to one panel and to the text the
 * server had (base), and is dropped when either is another one. The exception
 * is the text this page has sent itself: what was typed after it stays.
 */
function draft(input, panel, saved) {
  const key = draftKey(input.id);
  const kept = state.drafts.get(key);
  if (kept) {
    if (kept.sent !== undefined && kept.sent.trim() === saved.trim()) kept.base = saved;
    if (kept.panelId !== panel.id || kept.base !== saved || kept.text.trim() === saved.trim()) state.drafts.delete(key);
  }
  input.value = state.drafts.has(key) ? state.drafts.get(key).text : saved;
  input.addEventListener('input', () => {
    if (input.value === saved) state.drafts.delete(key);
    else state.drafts.set(key, { ...state.drafts.get(key), panelId: panel.id, base: saved, text: input.value });
  });
  return input;
}

function renderEditor() {
  const box = $('editor');
  $('editor-toolbar').hidden = !state.panels;
  if (!state.panels) {
    box.replaceChildren(state.panelsError
      ? emptyState('Панели не загрузились', state.panelsError)
      : emptyState('Править пока нечего', 'Панели появятся здесь после генерации главы.'));
    return;
  }
  // A finished job renders the editor anew: keep the cursor where it was.
  const active = document.activeElement;
  const focused = active && box.contains(active) && active.id ? active.id : '';
  const caret = focused && active.tagName === 'TEXTAREA' ? [active.selectionStart, active.selectionEnd] : null;
  box.replaceChildren(...state.panels.pages.map(editorPage));
  const again = focused && $(focused);
  if (again) {
    again.focus({ preventScroll: true });
    if (caret) again.setSelectionRange(...caret);
  }
}

function editorPage(page) {
  const exported = state.pages.some((p) => p.number === page.number);
  return el('section', { class: 'edit-page', 'aria-label': `Страница ${page.number}` },
    el('div', { class: 'edit-preview' },
      exported ? pageImage(page.number) : el('p', { class: 'hint' }, 'Файл страницы не найден.'),
      el('h3', {}, `Страница ${page.number}`),
      el('p', { class: 'hint' }, `Раскладка ${page.layout}`)),
    el('div', { class: 'edit-panels' }, ...page.panels.map(editorPanel)));
}

function editorPanel(panel) {
  const cast = panel.characters.map(characterName).join(', ');
  return el('article', { class: 'panel' },
    el('header', { class: 'panel-head' },
      el('h4', {}, `#${panel.number}`),
      el('span', {}, panel.id),
      el('span', {}, `план ${panel.shot_type}`),
      el('span', {}, `слот ${panel.slot}`),
      el('span', {}, cast || 'без персонажей')),
    panel.action ? el('p', { class: 'panel-action' }, panel.action) : null,
    ...panel.balloons.map((b) => letterField(panel, 'balloon', b,
      `Бабл ${b.index}: ${BALLOONS[b.kind] || b.kind}${b.speaker ? `, ${characterName(b.speaker)}` : ''}`)),
    ...panel.sfx.map((s) => letterField(panel, 'sfx', s, `SFX ${s.index}`)),
    regenField(panel));
}

function letterField(panel, field, item, label) {
  const input = draft(el('textarea', { id: `${field}-${panel.number}-${item.index}`, rows: 2, maxlength: 500 }), panel, item.text);
  const key = draftKey(input.id);
  const save = async () => {
    if (!input.value.trim()) {
      notify('Текст не может быть пустым.');
      input.focus();
      return;
    }
    // The id and not the number: the server looks for an id first.
    const text = input.value;
    if (!(await editJob('edit-balloon', { panel: panel.id, [field]: item.index, text }))) return;
    const kept = state.drafts.get(key);
    if (kept) kept.sent = text;
  };
  return el('div', { class: 'letter' },
    el('label', {}, label, input),
    button('Сохранить (0 GPU)', { 'data-job-action': true }, save));
}

function regenField(panel) {
  const seed = draft(el('input', {
    id: `seed-${panel.number}`, type: 'number', min: 0, max: 2147483647, step: 1, placeholder: 'следующий дубль',
  }), panel, '');
  const key = draftKey(seed.id);
  const regen = async () => {
    const body = { panel: panel.id };
    if (!seed.validity.valid) {
      notify('Seed — целое число от 0 до 2147483647. Оставьте поле пустым, чтобы получить следующий дубль.');
      seed.focus();
      return;
    }
    if (seed.value !== '') body.seed = Number(seed.value);
    if (!(await editJob('regen', body))) return;
    state.drafts.delete(key);
    seed.value = '';
  };
  return el('div', { class: 'regen' },
    el('label', {}, 'Seed (необязательно)', seed),
    button('Перегенерировать (1 GPU)', { 'data-job-action': true }, regen));
}

/** Starts a job of the editor and tells whether it was accepted. */
async function editJob(path, body) {
  const limit = budget($('edit-budget'));
  if (limit === null) {
    notify('Укажите бюджет операции больше нуля.');
    $('edit-budget').focus();
    return false;
  }
  try {
    await startJob(path, { ...body, max_usd: limit });
    return true;
  } catch (err) {
    notify(err);
    return false;
  }
}

function renderBible() {
  const box = $('bible');
  const characters = (state.bible && state.bible.characters) || [];
  const parts = [];
  if (state.bibleError) parts.push(emptyState('Данные о персонажах загрузились не полностью', state.bibleError));
  if (characters.length) parts.push(el('div', { class: 'cast' }, ...characters.map(characterCard)));
  else if (!state.bibleError) parts.push(emptyState('Персонажей пока нет', 'Они появятся после генерации первой главы и будут общими для всего проекта.'));
  if (state.canonLog.length) parts.push(canonTable());
  box.replaceChildren(...parts);
}

function characterCard(c) {
  const facts = el('dl', { class: 'facts' });
  const add = (name, value) => {
    const text = Array.isArray(value) ? value.join(', ') : value;
    if (text) facts.append(el('dt', {}, name), el('dd', {}, text));
  };
  add('Псевдонимы', c.aliases);
  for (const [key, name] of Object.entries(TRAITS)) add(name, (c.fixed_traits || {})[key]);
  add('Сейчас', c.arc_state);
  const refs = c.reference_images || [];
  return el('article', { class: 'character' },
    el('header', {}, el('h3', {}, c.name), el('p', {}, c.id)),
    facts.childElementCount ? facts : el('p', { class: 'hint' }, 'Внешность ещё не описана.'),
    refs.length
      ? el('details', {}, el('summary', {}, `Референсы: ${refs.length}`), el('ul', { class: 'refs' }, ...refs.map((r) => el('li', {}, r.key))))
      : el('p', { class: 'hint' }, 'Референсов нет.'));
}

function table(heads, rows) {
  return el('div', { class: 'table-wrap' }, el('table', {},
    el('thead', {}, el('tr', {}, ...heads.map((h) => el('th', { scope: 'col' }, h)))),
    el('tbody', {}, ...rows.map((cells) => el('tr', {}, ...cells.map((c) => el('td', {}, c)))))));
}

function canonTable() {
  return el('section', { class: 'canon' },
    el('h3', {}, 'История канона'),
    el('p', { class: 'hint' }, 'Главы в том порядке, в котором они впервые дополнили персонажей.'),
    table(['Глава', 'Новые персонажи'], state.canonLog.map((entry) => {
      const own = entry.project_id === state.project.id;
      const ch = own && state.project.chapters.find((c) => c.index === entry.chapter_index);
      const name = `${entry.chapter_index}. ${ch ? ch.title || ch.id : 'глава'}`;
      return [own ? name : `${entry.project_id}: ${name}`, entry.added.map(characterName).join(', ') || '—'];
    })));
}

function renderJobs() {
  $('jobs-scope').disabled = !state.chapterId;
  const box = $('jobs');
  if (state.jobsError) {
    box.replaceChildren(emptyState('Джобы не загрузились', state.jobsError));
    return;
  }
  if (!state.jobs.length) {
    box.replaceChildren(emptyState('Джоб пока нет', 'Здесь появится история генераций и правок с расходом по каждой.'));
    return;
  }
  const rows = [...state.jobs].reverse().map((j) => [
    j.job_id, j.chapter, KINDS[j.kind] || j.kind,
    el('div', {}, STATUSES[j.status] || j.status, j.error ? el('p', {}, `${j.error.code}: ${j.error.message}`) : null),
    `${money(j.spent_usd)} / ${money(j.limit_usd)}`, String(j.cache_hits), when(j.created_at),
  ]);
  box.replaceChildren(table(['Джоба', 'Глава', 'Действие', 'Статус', 'Расход / лимит', 'Из кэша', 'Создана'], rows));
}

// ---------- Forms ----------

/** Runs the submit of a form with its button disabled, errors go to the form. */
function handleSubmit(form, submit) {
  form.addEventListener('submit', async (event) => {
    event.preventDefault();
    const send = form.querySelector('[type=submit]');
    if (send.disabled) return;
    formError(form, '');
    send.disabled = true;
    try {
      await submit(form.elements);
    } catch (err) {
      formError(form, errorText(err));
    } finally {
      send.disabled = false;
      updateBusy();
    }
  });
}

/**
 * Shows what the server has already accepted. The form is reset and closed by
 * now, so an error goes to the notice. selectProject reports its own errors.
 */
async function showAccepted(what, open) {
  const [list, opened] = await Promise.all([settle(loadProjects()), settle(open())]);
  const err = opened.error || list.error;
  // Last, because opening a project clears the notice.
  if (err) notify(`${what}, но страница обновилась не полностью. ${errorText(err)}`);
}

async function createProject(fields) {
  const form = $('project-form');
  // form.elements.id and .title are the inputs, unlike form.id and form.title.
  const title = fields.title.value.trim();
  const id = fields.id.value.trim();
  if (!title) return formError(form, 'Введите название проекта.', fields.title);
  if (!fields.rights.value) return formError(form, RIGHTS_MISSING, fields.rights);
  const body = { title, rights: fields.rights.value };
  if (id) body.id = id;
  const project = await postJSON('/projects', body);
  form.reset();
  $('project-details').open = false;
  await showAccepted('Проект создан', () => selectProject(project.id));
  // Unless it did not open: the form would upload to the old project.
  if (state.project && state.project.id === project.id) $('chapter-details').open = true;
  return undefined;
}

async function uploadChapter(fields) {
  const form = $('chapter-form');
  const file = fields.file.files[0];
  if (!file) return formError(form, 'Выберите файл .txt, .docx или .epub.', fields.file);
  if (!/\.(txt|docx|epub)$/i.test(file.name)) return formError(form, HINTS.unsupported_format, fields.file);
  if (!fields.chapter.validity.valid) return formError(form, 'Номер главы — целое число от 0.', fields.chapter);
  if (!fields.rights.value) return formError(form, RIGHTS_MISSING, fields.rights);
  const projectId = state.project.id;
  const body = new FormData();
  body.append('rights', fields.rights.value);
  if (fields.title.value.trim()) body.append('title', fields.title.value.trim());
  if (fields.chapter.value) body.append('chapter', fields.chapter.value);
  body.append('file', file);
  const added = await api(`${projectPath(projectId)}/chapters`, { method: 'POST', body });
  form.reset();
  $('chapter-details').open = false;
  await showAccepted('Глава загружена', async () => {
    // Unless another project was opened while the file was on its way.
    if (!state.project || state.project.id !== projectId) return;
    state.tab = 'reader';
    await selectProject(projectId, added.id);
  });
  return undefined;
}

async function generate(fields) {
  const limit = budget(fields.max_usd);
  if (limit === null) return formError($('generate-form'), 'Укажите бюджет больше нуля.', fields.max_usd);
  const body = {
    manga_style: fields.manga_style.value,
    reading_dir: fields.reading_dir.value,
    max_usd: limit,
    illustrations: fields.illustrations.checked,
    discard_edits: fields.discard_edits.checked,
  };
  // Empty until /config is read: then the service takes its default.
  if (fields.storyboarder.value) body.storyboarder = fields.storyboarder.value;
  if (fields.style.value.trim()) body.style = fields.style.value.trim();
  const view = state.view;
  const sent = formSettings();
  await startJob('generate', body);
  // Otherwise the form is already of another chapter.
  if (view === state.view) {
    state.formFilled = sent;
    fields.discard_edits.checked = false;
  }
  return undefined;
}

// ---------- Start ----------

async function refreshAll() {
  clearNotice();
  state.version += 1;
  try {
    await Promise.all([loadProjects(), loadConfig()]);
    if (state.project) await refresh();
  } catch (err) {
    notify(err);
  }
}

function wire() {
  $('refresh').addEventListener('click', refreshAll);
  $('notice-close').addEventListener('click', clearNotice);
  handleSubmit($('project-form'), createProject);
  handleSubmit($('chapter-form'), uploadChapter);
  handleSubmit($('generate-form'), generate);
  $('layout-select').addEventListener('change', (event) => setLayout(event.target.value));
  for (const node of document.querySelectorAll('[data-layout]')) {
    node.addEventListener('click', () => setLayout(node.dataset.layout));
  }
  const tabs = [...document.querySelectorAll('[role=tab]')];
  for (const tab of tabs) {
    tab.addEventListener('click', () => selectTab(tab.dataset.tab));
    tab.addEventListener('keydown', (event) => {
      const step = { ArrowRight: 1, ArrowLeft: -1 }[event.key];
      if (!step) return;
      const shown = tabs.filter((t) => !t.hidden);
      const next = shown[(shown.indexOf(tab) + step + shown.length) % shown.length];
      selectTab(next.dataset.tab);
      next.focus();
    });
  }
  $('jobs-scope').addEventListener('change', async () => {
    if (await loadJobs(state.view)) renderJobs();
  });
}

async function start() {
  wire();
  const config = settle(loadConfig());
  await openAddress();
  // Last, because opening a project clears the notice. An error shown already
  // most likely has the same cause.
  const { error } = await config;
  if (error && $('notice').hidden) notify(error);
}

/** Opens what the address names. */
async function openAddress() {
  const [projectId, chapterId, tab] = readAddress();
  try {
    await loadProjects();
  } catch (err) {
    notify(err);
    return;
  }
  if (!state.projects.length) {
    $('welcome-title').textContent = 'Создайте первый проект';
    $('welcome-text').textContent = 'Задайте название и права на исходник, затем загрузите главу в .txt, .docx или .epub.';
    $('project-details').open = true;
    return;
  }
  if (['reader', 'editor', 'bible', 'jobs'].includes(tab)) state.tab = tab;
  if (state.projects.some((p) => p.id === projectId)) await selectProject(projectId, chapterId);
}

start();
