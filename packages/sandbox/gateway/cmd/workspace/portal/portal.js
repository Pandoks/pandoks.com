/** @typedef {{ default: string, min: string, max: string }} Bounds */
/** @typedef {{ name: string, image: string, cpu: Bounds, memory: Bounds, storage: Bounds }} Profile */
/** @typedef {{ user: string, profiles: Profile[], hardware: string[], tools: string[], imageRegistries: string[] }} Options */
/** @typedef {'starting' | 'running' | 'suspending' | 'suspended' | 'deleting'} State */
/**
 * @typedef {{
 *   id: string, name: string, profile: string, image: string, cpu: string, memory: string,
 *   storage: string, hardware: string, createdAt: string, state: State, message: string,
 *   tools: string[], keys: { type: string, fingerprint: string }[],
 *   ssh: { host: string, config: string, knownHosts: string }
 * }} Workspace
 */

const TRANSITION_REFRESH_MS = 3000;
const IDLE_REFRESH_MS = 30_000;
const COPIED_MS = 2000;
const WORKSPACES_PATH = '/api/workspaces';

/** @type {Record<string, number>} */
const UNITS = { m: 0.001, '': 1, Mi: 1 / 1024, Gi: 1 };

const PUBLIC_KEY_PATTERN = /^(ssh-|ecdsa-|sk-)\S+\s+AAAA\S+/;

/** @type {Record<string, { label: string, text: string }>} */
const PROFILES = {
  coding: { label: 'Coding', text: 'Git, GitHub CLI, Node.js and pnpm.' },
  web: { label: 'Web', text: 'Coding tools plus Playwright and Firefox.' },
  blender: { label: 'Blender', text: 'Coding tools plus Blender.' },
  video: { label: 'Video', text: 'Coding tools plus FFmpeg.' },
  ardia: {
    label: 'Ardia',
    text: 'Web tools plus a separate Ardia browser. Its session ends on suspend.'
  }
};

/** @type {Record<string, { label: string, text: string, command: string }>} */
const TOOLS = {
  blender: {
    label: 'Blender',
    text: 'Renders a packed .blend file or runs a Blender Python script on the CPU.',
    command: 'sandbox-run blender scene.blend render.png'
  },
  'blender-gpu': {
    label: 'Blender GPU',
    text: 'Renders a packed .blend file on a GPU. Waits until a GPU node is free.',
    command: 'sandbox-run blender-gpu scene.blend render.png'
  },
  firefox: {
    label: 'Firefox',
    text: "Runs a Playwright script in a separate worker. It can't see a dev server in the workspace.",
    command: 'sandbox-run firefox page.cjs page.png'
  },
  'video-frame': {
    label: 'Video frame',
    text: 'Saves the first frame of a video as a PNG.',
    command: 'sandbox-run video-frame clip.mp4 frame.png'
  }
};

/** @type {Record<string, string>} */
const HARDWARE = { standard: 'Standard', gpu: 'GPU' };

/** @type {Record<State, { label: string, icon: string, text: string }>} */
const STATES = {
  starting: { label: 'Starting', icon: 'changing', text: 'This page updates when it is ready.' },
  running: { label: 'Running', icon: 'running', text: 'Ready for SSH.' },
  suspending: { label: 'Suspending', icon: 'changing', text: 'Stopping processes.' },
  suspended: {
    label: 'Suspended',
    icon: 'suspended',
    text: 'Home and project files are kept. Resume to connect.'
  },
  deleting: { label: 'Deleting', icon: 'changing', text: 'Removing files and credentials.' }
};

/**
 * @template {Element} T
 * @param {ParentNode} parent
 * @param {string} selector
 * @param {new () => T} type
 */
function find(parent, selector, type) {
  const element = parent.querySelector(selector);
  if (!(element instanceof type)) throw new Error(`${selector} is missing`);
  return element;
}

const page = {
  refreshError: find(document, '#refresh-error', HTMLElement),
  listStatus: find(document, '#list-status', HTMLElement),
  list: find(document, '#workspace-list', HTMLElement),
  user: find(document, '#user', HTMLElement),
  copyStatus: find(document, '#copy-status', HTMLElement),
  workspaceItem: find(document, '#workspace-item', HTMLTemplateElement),
  profileChoice: find(document, '#profile-choice', HTMLTemplateElement),
  toolChoice: find(document, '#tool-choice', HTMLTemplateElement),
  toolItem: find(document, '#tool-item', HTMLTemplateElement)
};

const detail = {
  root: find(document, '#detail', HTMLElement),
  name: find(document, '#detail-name', HTMLElement),
  state: find(document, '#detail-state', HTMLElement),
  stateIcon: find(document, '#detail-state-icon', SVGUseElement),
  stateLabel: find(document, '#detail-state-label', HTMLElement),
  stateText: find(document, '#detail-state-text', HTMLElement),
  message: find(document, '#detail-message', HTMLElement),
  error: find(document, '#detail-error', HTMLElement),
  suspend: find(document, '#suspend', HTMLButtonElement),
  resume: find(document, '#resume', HTMLButtonElement),
  delete: find(document, '#delete', HTMLButtonElement),
  replaceKeys: find(document, '#replace-keys', HTMLButtonElement),
  sshConfig: find(document, '#ssh-config', HTMLElement),
  sshKnownHosts: find(document, '#ssh-known-hosts', HTMLElement),
  sshCommand: find(document, '#ssh-command', HTMLElement),
  profile: find(document, '#detail-profile', HTMLElement),
  cpu: find(document, '#detail-cpu', HTMLElement),
  memory: find(document, '#detail-memory', HTMLElement),
  storage: find(document, '#detail-storage', HTMLElement),
  hardware: find(document, '#detail-hardware', HTMLElement),
  created: find(document, '#detail-created', HTMLElement),
  image: find(document, '#detail-image', HTMLElement),
  tools: find(document, '#detail-tools', HTMLElement),
  toolsEmpty: find(document, '#detail-tools-empty', HTMLElement),
  editTools: find(document, '#edit-tools', HTMLButtonElement),
  keys: find(document, '#detail-keys', HTMLElement)
};

const launch = {
  root: find(document, '#launch', HTMLFormElement),
  heading: find(document, '#launch-heading', HTMLElement),
  optionsStatus: find(document, '#options-status', HTMLElement),
  fields: find(document, '#launch-fields', HTMLElement),
  profiles: find(document, '#profile-choices', HTMLElement),
  tools: find(document, '#launch-tools', HTMLElement),
  name: find(document, '#launch-name', HTMLInputElement),
  keys: find(document, '#launch-keys', HTMLTextAreaElement),
  cpu: find(document, '#launch-cpu', HTMLInputElement),
  cpuHint: find(document, '#launch-cpu-hint', HTMLElement),
  memory: find(document, '#launch-memory', HTMLInputElement),
  memoryHint: find(document, '#launch-memory-hint', HTMLElement),
  storage: find(document, '#launch-storage', HTMLInputElement),
  storageHint: find(document, '#launch-storage-hint', HTMLElement),
  hardware: find(document, '#launch-hardware', HTMLSelectElement),
  gpuHint: find(document, '#gpu-hint', HTMLElement),
  image: find(document, '#launch-image', HTMLInputElement),
  registries: find(document, '#image-registries', HTMLElement),
  error: find(document, '#launch-error', HTMLElement),
  submit: find(document, '#launch-submit', HTMLButtonElement)
};

const suspendDialog = find(document, '#suspend-dialog', HTMLDialogElement);
const toolsDialog = find(document, '#tools-dialog', HTMLDialogElement);
const keysDialog = find(document, '#keys-dialog', HTMLDialogElement);
const deleteDialog = find(document, '#delete-dialog', HTMLDialogElement);
const toolChoices = find(document, '#tool-choices', HTMLElement);
const newKeys = find(document, '#new-keys', HTMLTextAreaElement);
const deleteName = find(document, '#delete-name', HTMLInputElement);
const suspendSubmit = find(suspendDialog, 'button:not([type])', HTMLButtonElement);
const toolsSubmit = find(toolsDialog, 'button:not([type])', HTMLButtonElement);
const keysSubmit = find(keysDialog, 'button:not([type])', HTMLButtonElement);
const deleteSubmit = find(deleteDialog, 'button:not([type])', HTMLButtonElement);

/** @type {Options | undefined} */
let options;
/** @type {Workspace[] | undefined} */
let workspaces;
/** @type {Workspace | undefined} */
let selected;
/** @type {Workspace | undefined} */
let dialogTarget;
/** @type {ReturnType<typeof setTimeout> | undefined} */
let refreshTimer;
let revision = 0;

/** @type {Set<string>} */
const pendingPaths = new Set();
/** @type {Map<string, HTMLElement>} */
const listItems = new Map();

/** @param {unknown} error */
function getErrorMessage(error) {
  return error instanceof Error ? error.message : String(error);
}

/**
 * @param {string} method
 * @param {string} path
 * @param {object} [body]
 * @returns {Promise<unknown>}
 */
async function request(method, path, body) {
  const response = await fetch(path, {
    method,
    headers: body && { 'Content-Type': 'application/json' },
    body: body && JSON.stringify(body)
  });
  if (response.status === 204) return undefined;
  if (response.headers.get('Content-Type') !== 'application/json') {
    throw new Error(`unexpected response with status ${response.status}`);
  }

  const result = /** @type {unknown} */ (await response.json());
  if (!response.ok) throw new Error(/** @type {{ error: string }} */ (result).error);
  return result;
}

/** @param {string} quantity */
function parseQuantity(quantity) {
  const [, number, unit] = /^(\d+)([A-Za-z]*)$/.exec(quantity) ?? [];
  return Number((Number(number) * UNITS[unit]).toFixed(2));
}

/**
 * @param {Element} element
 * @param {string} text
 */
function setText(element, text) {
  if (element.textContent !== text) element.textContent = text;
}

/**
 * @param {string} selector
 * @param {string} text
 */
function setAllText(selector, text) {
  for (const element of document.querySelectorAll(selector)) setText(element, text);
}

/** @param {HTMLTemplateElement} template */
function cloneTemplate(template) {
  return /** @type {DocumentFragment} */ (template.content.cloneNode(true));
}

/** @param {string} profile */
function getProfileLabel(profile) {
  return PROFILES[profile]?.label ?? profile;
}

/** @param {string} hardware */
function getHardwareLabel(hardware) {
  return HARDWARE[hardware] ?? hardware;
}

/** @param {string} tool */
function getTool(tool) {
  return TOOLS[tool] ?? { label: tool, text: '', command: `sandbox-run ${tool} input output` };
}

/** @param {Workspace[]} current */
function renderList(current) {
  const ids = new Set(current.map((workspace) => workspace.id));
  for (const [id, item] of listItems) {
    if (ids.has(id)) continue;
    item.remove();
    listItems.delete(id);
  }

  for (const [index, workspace] of current.entries()) {
    let item = listItems.get(workspace.id);
    if (!item) {
      item = find(cloneTemplate(page.workspaceItem), 'li', HTMLElement);
      find(item, 'a', HTMLAnchorElement).href = `#${workspace.id}`;
      listItems.set(workspace.id, item);
    }

    const state = STATES[workspace.state];
    item.dataset.state = workspace.state;
    find(item, 'use', SVGUseElement).setAttribute('href', `#icon-${state.icon}`);
    setText(find(item, '.item-name', HTMLElement), workspace.name);
    setText(
      find(item, '.item-meta', HTMLElement),
      `${state.label}, ${getProfileLabel(workspace.profile)}`
    );

    const isCurrent = location.hash !== '#new' && workspace === selected;
    find(item, 'a', HTMLAnchorElement).ariaCurrent = isCurrent ? 'page' : null;

    if (page.list.children[index] !== item) {
      page.list.insertBefore(item, page.list.children[index] ?? null);
    }
  }
}

/** @param {string[]} tools */
function renderTools(tools) {
  detail.toolsEmpty.hidden = tools.length > 0;
  if (detail.tools.dataset.names === tools.join()) return;
  detail.tools.dataset.names = tools.join();
  detail.tools.replaceChildren(
    ...tools.map((name) => {
      const { label, text, command } = getTool(name);
      const item = cloneTemplate(page.toolItem);
      const button = find(item, 'button', HTMLButtonElement);
      const example = find(item, 'pre', HTMLElement);
      find(item, 'strong', HTMLElement).textContent = label;
      find(item, '.hint', HTMLElement).textContent = text;
      example.id = `tool-${name}`;
      example.ariaLabel = `${label} command`;
      example.textContent = command;
      button.dataset.copy = example.id;
      button.addEventListener('click', () => void copyText(button));
      return item;
    })
  );
}

/** @param {Workspace} workspace */
function renderDetail(workspace) {
  const state = STATES[workspace.state];
  const isSuspended = workspace.state === 'suspended' || workspace.state === 'suspending';
  const isDeleting = workspace.state === 'deleting';

  setText(detail.name, workspace.name);
  detail.state.dataset.state = workspace.state;
  detail.stateIcon.setAttribute('href', `#icon-${state.icon}`);
  setText(detail.stateLabel, state.label);
  setText(detail.stateText, state.text);
  setText(detail.message, workspace.message);
  detail.message.hidden = !workspace.message;
  detail.suspend.hidden = isSuspended || isDeleting;
  detail.resume.hidden = !isSuspended;
  detail.delete.hidden = isDeleting;
  detail.replaceKeys.hidden = isDeleting;
  detail.editTools.hidden = isDeleting;

  setText(detail.sshConfig, workspace.ssh.config);
  setText(detail.sshKnownHosts, workspace.ssh.knownHosts);
  setText(detail.sshCommand, `ssh ${workspace.ssh.host}`);
  setAllText('[data-ssh-host]', workspace.ssh.host);

  setText(detail.profile, getProfileLabel(workspace.profile));
  setText(detail.cpu, `${parseQuantity(workspace.cpu)} CPU`);
  setText(detail.memory, `${parseQuantity(workspace.memory)} GiB`);
  setText(detail.storage, `${parseQuantity(workspace.storage)} GiB`);
  setText(detail.hardware, getHardwareLabel(workspace.hardware));
  setText(
    detail.created,
    new Date(workspace.createdAt).toLocaleDateString([], { dateStyle: 'medium' })
  );
  setText(detail.image, workspace.image);
  renderTools(workspace.tools);

  if (
    detail.keys.textContent !== workspace.keys.map((key) => key.type + key.fingerprint).join('')
  ) {
    detail.keys.replaceChildren(
      ...workspace.keys.map((key) => {
        const item = document.createElement('li');
        const type = document.createElement('span');
        const fingerprint = document.createElement('code');
        type.textContent = key.type;
        fingerprint.textContent = key.fingerprint;
        item.append(type, fingerprint);
        return item;
      })
    );
  }
}

function renderPending() {
  const targetPath = `${WORKSPACES_PATH}/${dialogTarget?.id}`;
  launch.fields.inert = launch.submit.disabled = pendingPaths.has(WORKSPACES_PATH);
  detail.resume.disabled = pendingPaths.has(`${WORKSPACES_PATH}/${selected?.id}/resume`);
  detail.editTools.disabled =
    !options || pendingPaths.has(`${WORKSPACES_PATH}/${selected?.id}/tools`);
  suspendSubmit.disabled = pendingPaths.has(`${targetPath}/suspend`);
  toolsSubmit.disabled = pendingPaths.has(`${targetPath}/tools`);
  keysSubmit.disabled = pendingPaths.has(`${targetPath}/keys`);
  deleteSubmit.disabled = pendingPaths.has(targetPath) || deleteName.value !== dialogTarget?.name;
}

function render() {
  let route = location.hash.slice(1);
  if (workspaces && route && route !== 'new' && !workspaces.some(({ id }) => id === route)) {
    history.replaceState(null, '', '#');
    route = '';
  }
  const selectedId = route && route !== 'new' ? route : selected?.id;
  const previousId = selected?.id;
  selected = workspaces?.find(({ id }) => id === selectedId) ?? workspaces?.[0];
  if (selected?.id !== previousId) detail.error.textContent = '';

  const isLaunching = route === 'new' || workspaces?.length === 0;
  document.body.dataset.page = route ? 'content' : 'list';
  launch.root.hidden = !isLaunching;
  detail.root.hidden = isLaunching || !selected;
  page.listStatus.hidden = Boolean(workspaces?.length);
  if (workspaces) {
    setText(page.listStatus, 'No workspaces yet');
    renderList(workspaces);
  }
  if (selected) renderDetail(selected);
  renderPending();
  document.title =
    route && !isLaunching && selected ? `${selected.name} - Workspaces` : 'Workspaces';
}

async function refresh() {
  clearTimeout(refreshTimer);
  const current = ++revision;
  let hasFailed = false;
  try {
    const result = await request('GET', WORKSPACES_PATH);
    if (current !== revision) return;
    workspaces = /** @type {{ workspaces: Workspace[] }} */ (result).workspaces.sort((a, b) =>
      a.name.localeCompare(b.name)
    );
  } catch (error) {
    if (current !== revision) return;
    hasFailed = true;
    setText(page.refreshError, `Can't refresh workspaces: ${getErrorMessage(error)}`);
    if (!workspaces) setText(page.listStatus, 'Workspaces are unavailable');
  }
  page.refreshError.hidden = !hasFailed;
  render();

  const isChanging = workspaces?.some(({ state }) => state !== 'running' && state !== 'suspended');
  if (!document.hidden) {
    refreshTimer = setTimeout(
      () => void refresh(),
      hasFailed || isChanging ? TRANSITION_REFRESH_MS : IDLE_REFRESH_MS
    );
  }
}

/**
 * @param {string} path
 * @param {HTMLElement} errorElement
 * @param {() => Promise<void>} action
 * @param {() => boolean} [isCurrent]
 */
async function submit(path, errorElement, action, isCurrent = () => true) {
  if (pendingPaths.has(path)) return;
  pendingPaths.add(path);
  renderPending();
  errorElement.textContent = '';
  revision++;
  let problem = '';
  try {
    await action();
  } catch (error) {
    problem = getErrorMessage(error);
  }
  pendingPaths.delete(path);
  renderPending();
  if (isCurrent()) errorElement.textContent = problem;
  await refresh();
}

/**
 * @param {HTMLInputElement} input
 * @param {HTMLElement} hint
 * @param {Bounds} bounds
 * @param {string} unit
 */
function setBounds(input, hint, bounds, unit) {
  const min = parseQuantity(bounds.min);
  const max = parseQuantity(bounds.max);
  input.min = String(min);
  input.max = String(max);
  // NOTE: browsers apply defaultValue only to inputs the user has not edited, so edits survive a profile change.
  input.defaultValue = String(parseQuantity(bounds.default));
  hint.textContent = `${min} to ${max} ${unit}`;
}

/** @param {string} name */
function applyProfile(name) {
  const profile = options?.profiles.find((candidate) => candidate.name === name);
  if (!profile) return;
  setBounds(launch.cpu, launch.cpuHint, profile.cpu, 'CPU');
  setBounds(launch.memory, launch.memoryHint, profile.memory, 'GiB');
  setBounds(launch.storage, launch.storageHint, profile.storage, 'GiB');
}

function renderHardwareHint() {
  launch.gpuHint.hidden = launch.hardware.value !== 'gpu';
}

/**
 * @param {HTMLElement} container
 * @param {string[]} available
 * @param {string[]} enabled
 */
function renderToolChoices(container, available, enabled) {
  container.replaceChildren(
    ...[...new Set([...available, ...enabled])].map((name) => {
      const { label, text } = getTool(name);
      const choice = cloneTemplate(page.toolChoice);
      const input = find(choice, 'input', HTMLInputElement);
      input.value = name;
      input.defaultChecked = enabled.includes(name);
      find(choice, '.choice-name', HTMLElement).textContent = label;
      find(choice, '.choice-text', HTMLElement).textContent = available.includes(name)
        ? text
        : 'No longer available.';
      return choice;
    })
  );
}

/** @param {HTMLElement} container */
function readTools(container) {
  return [...container.querySelectorAll('input')]
    .filter((input) => input.checked)
    .map((input) => input.value);
}

/** @param {Options} loaded */
function renderOptions(loaded) {
  page.user.textContent = `Signed in as ${loaded.user}`;
  launch.registries.textContent = loaded.imageRegistries.join(' or ');
  launch.hardware.replaceChildren(
    ...loaded.hardware.map((hardware) => new Option(getHardwareLabel(hardware), hardware))
  );
  renderHardwareHint();

  launch.profiles.replaceChildren(
    ...loaded.profiles.map(({ name }, index) => {
      const choice = cloneTemplate(page.profileChoice);
      const input = find(choice, 'input', HTMLInputElement);
      input.value = name;
      input.checked = index === 0;
      find(choice, 'use', SVGUseElement).setAttribute('href', `#icon-${name}`);
      find(choice, '.choice-name', HTMLElement).textContent = getProfileLabel(name);
      find(choice, '.choice-text', HTMLElement).textContent = PROFILES[name]?.text ?? '';
      return choice;
    })
  );
  applyProfile(loaded.profiles[0].name);
  renderToolChoices(launch.tools, loaded.tools, []);

  launch.optionsStatus.hidden = true;
  launch.fields.hidden = false;
}

async function loadOptions() {
  launch.optionsStatus.textContent = 'Loading profiles';
  try {
    options = /** @type {Options} */ (await request('GET', '/api/options'));
    renderOptions(options);
    renderPending();
  } catch (error) {
    launch.optionsStatus.textContent = `Can't load profiles: ${getErrorMessage(error)}. Reload the page to try again.`;
  }
}

/** @param {HTMLTextAreaElement} textarea */
function readPublicKeys(textarea) {
  const lines = textarea.value
    .split('\n')
    .map((line) => line.trim())
    .filter(Boolean);
  let problem = '';
  if (textarea.value.includes('PRIVATE KEY')) {
    problem = 'This is a private key. It was not sent. Paste the .pub file instead.';
  } else if (!lines.every((line) => PUBLIC_KEY_PATTERN.test(line))) {
    problem = 'Each line must be one public key, such as ssh-ed25519 AAAA...';
  } else if (lines.length > 10) {
    problem = 'Use at most 10 keys.';
  }
  textarea.setCustomValidity(problem);
  return lines;
}

/** @param {HTMLInputElement} input */
function getOverride(input) {
  return input.value === input.defaultValue ? undefined : input.valueAsNumber;
}

async function launchWorkspace() {
  const cpu = getOverride(launch.cpu);
  const memory = getOverride(launch.memory);
  const storage = getOverride(launch.storage);
  const submittedHash = location.hash;
  const created = /** @type {Workspace} */ (
    await request('POST', WORKSPACES_PATH, {
      name: launch.name.value,
      profile: find(launch.profiles, ':checked', HTMLInputElement).value,
      publicKeys: readPublicKeys(launch.keys),
      tools: readTools(launch.tools),
      cpu: cpu && `${Math.round(cpu * 1000)}m`,
      memory: memory && `${Math.round(memory * 1024)}Mi`,
      storage: storage && `${storage}Gi`,
      hardware: launch.hardware.value,
      image: launch.image.value.trim() || undefined
    })
  );

  launch.name.value = '';
  launch.image.value = '';
  for (const input of launch.tools.querySelectorAll('input')) input.checked = false;
  workspaces = [...(workspaces ?? []), created];
  if (location.hash === submittedHash) location.hash = created.id;
}

/** @param {HTMLDialogElement} dialog */
function openDialog(dialog) {
  if (!selected) return;
  // A copy, so a late reply can tell this opening of the dialog from an earlier one.
  dialogTarget = { ...selected };
  setAllText('[data-target-name]', selected.name);
  setAllText('[data-target-host]', selected.ssh.host);
  find(dialog, 'form', HTMLFormElement).reset();
  find(dialog, '.error', HTMLElement).textContent = '';
  renderPending();
  dialog.showModal();
}

/**
 * @param {HTMLDialogElement} dialog
 * @param {string} method
 * @param {string} action
 * @param {(target: Workspace) => object | undefined} readBody
 */
function handleDialogSubmit(dialog, method, action, readBody) {
  const form = find(dialog, 'form', HTMLFormElement);
  form.addEventListener('submit', (event) => {
    event.preventDefault();
    const target = dialogTarget;
    if (!target) return;
    const body = readBody(target);
    if (!form.reportValidity()) return;

    const path = `${WORKSPACES_PATH}/${target.id}${action}`;
    const isCurrent = () => dialogTarget === target;
    void submit(
      path,
      find(dialog, '.error', HTMLElement),
      async () => {
        const updated = /** @type {Workspace | undefined} */ (await request(method, path, body));
        if (updated) {
          workspaces = workspaces?.map((item) => (item.id === updated.id ? updated : item));
          render();
        }
        if (isCurrent()) dialog.close();
      },
      isCurrent
    );
  });
}

/** @param {HTMLButtonElement} button */
async function copyText(button) {
  const source = find(document, `#${button.dataset.copy}`, HTMLElement);
  const label = find(button, 'span', HTMLElement);
  const icon = find(button, 'use', SVGUseElement);
  try {
    await navigator.clipboard.writeText(source.textContent);
    label.textContent = 'Copied';
    icon.setAttribute('href', '#icon-check');
  } catch {
    getSelection()?.selectAllChildren(source);
    label.textContent = 'Copy failed, text selected';
  }
  page.copyStatus.textContent = label.textContent;
  setTimeout(() => {
    label.textContent = 'Copy';
    icon.setAttribute('href', '#icon-copy');
    page.copyStatus.textContent = '';
  }, COPIED_MS);
}

detail.suspend.addEventListener('click', () => openDialog(suspendDialog));
detail.editTools.addEventListener('click', () => {
  if (!selected || !options) return;
  renderToolChoices(toolChoices, options.tools, selected.tools);
  openDialog(toolsDialog);
});
detail.replaceKeys.addEventListener('click', () => openDialog(keysDialog));
detail.delete.addEventListener('click', () => openDialog(deleteDialog));
detail.resume.addEventListener('click', () => {
  if (!selected) return;
  const { id } = selected;
  const path = `${WORKSPACES_PATH}/${id}/resume`;
  void submit(
    path,
    detail.error,
    async () => {
      await request('POST', path);
    },
    () => selected?.id === id
  );
});

handleDialogSubmit(suspendDialog, 'POST', '/suspend', () => undefined);
handleDialogSubmit(toolsDialog, 'PUT', '/tools', () => ({ tools: readTools(toolChoices) }));
handleDialogSubmit(keysDialog, 'PUT', '/keys', () => ({ publicKeys: readPublicKeys(newKeys) }));
handleDialogSubmit(deleteDialog, 'DELETE', '', ({ name }) => {
  deleteName.setCustomValidity(deleteName.value === name ? '' : `Type ${name} to confirm.`);
  return undefined;
});

deleteName.addEventListener('input', renderPending);

launch.profiles.addEventListener('change', () => {
  applyProfile(find(launch.profiles, ':checked', HTMLInputElement).value);
});
launch.hardware.addEventListener('change', renderHardwareHint);
launch.root.addEventListener('submit', (event) => {
  event.preventDefault();
  readPublicKeys(launch.keys);
  if (launch.root.reportValidity()) void submit(WORKSPACES_PATH, launch.error, launchWorkspace);
});

for (const button of document.querySelectorAll('button[data-copy]')) {
  if (button instanceof HTMLButtonElement) {
    button.addEventListener('click', () => void copyText(button));
  }
}

globalThis.addEventListener('hashchange', (event) => {
  (event.oldURL.endsWith('#new') ? launch.error : detail.error).textContent = '';
  render();
  scrollTo(0, 0);
  (launch.root.hidden ? detail.name : launch.heading).focus();
});
document.addEventListener('visibilitychange', () => {
  if (!document.hidden) void refresh();
});

render();
void loadOptions();
void refresh();
