/** @typedef {{ default: string, min: string, max: string }} Bounds */
/** @typedef {{ name: string, image: string, cpu: Bounds, memory: Bounds, storage: Bounds }} Profile */
/** @typedef {{ user: string, profiles: Profile[], hardware: string[], tools: string[], imageRegistries: string[] }} Options */
/** @typedef {{ id: string, name: string, tools: string[], online: boolean }} Device */
/** @typedef {'starting' | 'running' | 'suspending' | 'suspended' | 'deleting'} State */
/**
 * @typedef {{
 *   id: string, resourceVersion: string, name: string, profile: string, image: string, cpu: string, memory: string,
 *   storage: string, hardware: string, createdAt: string, state: State, message: string,
 *   tools: string[], deviceByTool?: Record<string, string>, keys: { type: string, fingerprint: string }[],
 *   ssh: { host: string, config: string, knownHosts: string }
 * }} Workspace
 */

const TRANSITION_REFRESH_MS = 3000;
const IDLE_REFRESH_MS = 30_000;
const COPIED_MS = 2000;
const WORKSPACES_PATH = '/api/workspaces';
const DEVICES_PATH = '/api/devices';
const LOCAL_ORIGIN = 'http://localhost:18080';

/** @type {Record<string, number>} */
const UNITS = { m: 0.001, '': 1, Mi: 1 / 1024, Gi: 1 };

const PUBLIC_KEY_PATTERN = /^(ssh-|ecdsa-|sk-)\S+\s+AAAA\S+/;

/** @type {Record<string, { label: string, text: string }>} */
const PROFILES = {
  coding: { label: 'Coding', text: 'Git, GitHub CLI, Node.js and pnpm.' },
  web: {
    label: 'Web',
    text: 'Coding tools plus Playwright Core and an Ardia browser. Connect over CDP at http://localhost:9222. Its session ends on suspend.'
  },
  blender: { label: 'Blender', text: 'Coding tools plus Blender.' },
  video: { label: 'Video', text: 'Coding tools plus FFmpeg.' }
};

/** @type {Record<string, { label: string, text: string, deviceText?: string, command: string }>} */
const TOOLS = {
  ardia: {
    label: 'Ardia',
    text: "Runs a Playwright script against an Ardia browser in a separate worker. It can't see a dev server in the workspace.",
    command: 'sandbox-run ardia page.cjs page.png'
  },
  blender: {
    label: 'Blender',
    text: 'Renders a packed .blend file or runs a Blender Python script on the CPU.',
    deviceText: 'Renders a packed .blend file on the CPU. Python scripts need the shared cluster.',
    command: 'sandbox-run blender scene.blend render.png'
  },
  'blender-gpu': {
    label: 'Blender GPU',
    text: 'Renders a packed .blend file on a GPU. Waits until a GPU node is free.',
    deviceText: "Renders a packed .blend file on your device's NVIDIA GPU.",
    command: 'sandbox-run blender-gpu scene.blend render.png'
  },
  'ml-gpu': {
    label: 'ML GPU',
    text: 'Runs a Python script on a shared NVIDIA GPU. Save the result to RUN_OUTPUT.',
    command: 'sandbox-run ml-gpu train.py model.pt'
  },
  'video-frame': {
    label: 'Video frame',
    text: 'Saves the first frame of a video as a PNG.',
    command: 'sandbox-run video-frame clip.mp4 frame.png'
  }
};

/** @type {Record<string, string>} */
const HARDWARE = { standard: 'Standard', gpu: 'GPU' };

/** @type {Record<string, string>} */
const UNSIGNED_HINTS = {
  linux: '',
  darwin:
    "The runner isn't signed. If macOS blocks it, open System Settings → Privacy & Security and choose Open Anyway.",
  windows: "The runner isn't signed. If Windows blocks it, choose More info, then Run anyway."
};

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
  toolItem: find(document, '#tool-item', HTMLTemplateElement),
  deviceItem: find(document, '#device-item', HTMLTemplateElement)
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
  automaticTools: find(document, '#launch-tools-automatic', HTMLInputElement),
  defaultTools: find(document, '#launch-tools-default', HTMLElement),
  customTools: find(document, '#launch-tools-custom', HTMLFieldSetElement),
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

const devicesPage = {
  root: find(document, '#devices', HTMLElement),
  link: find(document, '#devices-link', HTMLAnchorElement),
  heading: find(document, '#devices-heading', HTMLElement),
  status: find(document, '#devices-status', HTMLElement),
  list: find(document, '#device-list', HTMLElement)
};

const setup = {
  root: find(document, '#setup', HTMLDetailsElement),
  os: find(document, '#setup-os', HTMLSelectElement),
  arch: find(document, '#setup-arch', HTMLSelectElement),
  name: find(document, '#setup-name', HTMLInputElement),
  video: find(document, '#setup-video', HTMLInputElement),
  blender: find(document, '#setup-blender', HTMLInputElement),
  gpu: find(document, '#setup-gpu', HTMLInputElement),
  gpuChoice: find(document, '#setup-gpu-choice', HTMLElement),
  problem: find(document, '#setup-problem', HTMLElement),
  steps: find(document, '#setup-steps', HTMLElement),
  user: find(document, '#setup-user', HTMLElement),
  images: find(document, '#setup-images', HTMLElement),
  build: find(document, '#setup-build', HTMLElement),
  buildWindows: find(document, '#setup-build-windows', HTMLElement),
  download: find(document, '#setup-download', HTMLAnchorElement),
  unsigned: find(document, '#setup-unsigned', HTMLElement),
  pair: find(document, '#setup-pair', HTMLElement),
  run: find(document, '#setup-run', HTMLElement)
};

const suspendDialog = find(document, '#suspend-dialog', HTMLDialogElement);
const toolsDialog = find(document, '#tools-dialog', HTMLDialogElement);
const keysDialog = find(document, '#keys-dialog', HTMLDialogElement);
const deleteDialog = find(document, '#delete-dialog', HTMLDialogElement);
const deviceDialog = find(document, '#device-dialog', HTMLDialogElement);
const deviceTargetName = find(document, '#device-target', HTMLElement);
const deviceUses = find(document, '#device-uses', HTMLElement);
const toolChoices = find(document, '#tool-choices', HTMLElement);
const newKeys = find(document, '#new-keys', HTMLTextAreaElement);
const deleteName = find(document, '#delete-name', HTMLInputElement);
const suspendSubmit = find(suspendDialog, 'button:not([type])', HTMLButtonElement);
const toolsSubmit = find(toolsDialog, 'button:not([type])', HTMLButtonElement);
const keysSubmit = find(keysDialog, 'button:not([type])', HTMLButtonElement);
const deleteSubmit = find(deleteDialog, 'button:not([type])', HTMLButtonElement);
const deviceSubmit = find(deviceDialog, 'button:not([type])', HTMLButtonElement);

/** @type {Options | undefined} */
let options;
/** @type {Workspace[] | undefined} */
let workspaces;
/** @type {Workspace | undefined} */
let selected;
/** @type {Workspace | undefined} */
let dialogTarget;
/** @type {Device[] | undefined} */
let devices;
/** @type {Device | undefined} */
let deviceTarget;
/** @type {ReturnType<typeof setTimeout> | undefined} */
let workspaceTimer;
/** @type {ReturnType<typeof setTimeout> | undefined} */
let deviceTimer;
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

/** @param {string} id */
function getDestination(id) {
  if (!devices) {
    return { label: 'Private device (status unavailable)', text: "Can't check this device now." };
  }
  const device = devices.find((candidate) => candidate.id === id);
  if (!device) {
    return {
      label: 'Removed device',
      text: 'Runs fail until you choose another place to run this tool.'
    };
  }
  return device.online
    ? {
        label: `${device.name} (online)`,
        text: 'If it goes offline, runs fail. They never move to the shared cluster.'
      }
    : { label: `${device.name} (offline)`, text: 'Runs fail until this device is back online.' };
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

    const isCurrent = !detail.root.hidden && workspace === selected;
    find(item, 'a', HTMLAnchorElement).ariaCurrent = isCurrent ? 'page' : null;

    if (page.list.children[index] !== item) {
      page.list.insertBefore(item, page.list.children[index] ?? null);
    }
  }
}

/** @param {Workspace} workspace */
function renderTools({ tools, deviceByTool = {} }) {
  const destinations = tools.map(
    (name) => deviceByTool[name] && getDestination(deviceByTool[name])
  );
  const rendered = JSON.stringify([tools, destinations]);
  detail.toolsEmpty.hidden = tools.length > 0;
  if (detail.tools.dataset.rendered === rendered) return;
  detail.tools.dataset.rendered = rendered;
  detail.tools.replaceChildren(
    ...tools.map((name, index) => {
      const { label, text, deviceText, command } = getTool(name);
      const destination = destinations[index];
      const item = cloneTemplate(page.toolItem);
      const button = find(item, 'button', HTMLButtonElement);
      const example = find(item, 'pre', HTMLElement);
      find(item, 'strong', HTMLElement).textContent = label;
      find(item, '.tool-destination', HTMLElement).textContent = destination
        ? `${destination.label}. ${destination.text}`
        : '';
      find(item, '.hint', HTMLElement).textContent = destination ? (deviceText ?? text) : text;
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
  renderTools(workspace);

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

function renderDevices() {
  if (devices) {
    setText(devicesPage.status, devices.length > 0 ? '' : 'No devices are paired yet.');
  }

  const rendered = JSON.stringify(devices ?? null);
  if (devicesPage.list.dataset.rendered === rendered) return;
  devicesPage.list.dataset.rendered = rendered;
  devicesPage.list.replaceChildren(
    ...(devices ?? []).map((device) => {
      const item = cloneTemplate(page.deviceItem);
      const button = find(item, 'button', HTMLButtonElement);
      const state = device.online ? 'Online' : 'Offline';
      find(item, 'li', HTMLElement).dataset.state = state.toLowerCase();
      find(item, 'use', SVGUseElement).setAttribute(
        'href',
        device.online ? '#icon-running' : '#icon-offline'
      );
      find(item, 'strong', HTMLElement).textContent = device.name;
      find(item, '.hint', HTMLElement).textContent =
        `${state}. ${device.tools.map((tool) => getTool(tool).label).join(', ')}`;
      find(item, 'code', HTMLElement).textContent = device.id;
      button.ariaLabel = `Remove ${device.name}`;
      button.addEventListener('click', () => openDeviceDialog(device));
      return item;
    })
  );

  if (options) refreshToolChoices(launch.tools);
  if (toolsDialog.open) refreshToolChoices(toolChoices);
}

function renderSetup() {
  const isWindows = setup.os.value === 'windows';
  setup.gpuChoice.hidden = setup.os.value === 'darwin';
  setup.gpu.disabled = setup.gpuChoice.hidden || !setup.blender.checked;

  let problem = '';
  if (!options) {
    problem = 'Loading your account. Reload the page if this message stays.';
  } else if (!setup.name.checkValidity()) {
    problem = 'Enter a device name with lowercase letters, digits and hyphens.';
  } else if (!setup.video.checked && !setup.blender.checked) {
    problem = 'Choose Video frame, Blender or both.';
  }
  setText(setup.problem, problem);
  setup.steps.hidden = Boolean(problem);
  if (problem || !options) return;

  const file = `workspace-runner-${setup.os.value}-${setup.arch.value}${isWindows ? '.exe' : ''}`;
  const runner = isWindows ? `& "$HOME\\Downloads\\${file}"` : `~/Downloads/${file}`;
  const lineBreak = isWindows ? ' `\n  ' : ' \\\n  ';
  const images = [
    ...(setup.video.checked ? [{ flag: '--video-image', target: 'workspace-video' }] : []),
    ...(setup.blender.checked ? [{ flag: '--blender-image', target: 'sandbox-blender' }] : [])
  ].map(({ flag, target }) => ({
    flag,
    inspect: `docker image inspect --format '{{.Id}}' localhost:12345/${target}:latest`,
    build: `docker build -f packages/sandbox/Dockerfile --target ${target} -t localhost:12345/${target}:latest .`
  }));
  const quotedUser = isWindows
    ? options.user.replaceAll(/['\u2018-\u201B]/g, '$&$&')
    : options.user.replaceAll("'", String.raw`'\''`);

  setup.images.textContent = images.map(({ inspect }) => inspect).join('\n');
  setup.build.textContent = images.map(({ build }) => build).join('\n');
  setup.buildWindows.hidden = !isWindows;
  setup.download.href = `/api/downloads/${encodeURIComponent(file)}`;
  setup.download.textContent = `Download ${file}`;
  setup.unsigned.textContent = UNSIGNED_HINTS[setup.os.value];
  setAllText('[data-setup-shell]', isWindows ? 'PowerShell' : 'a terminal');
  setup.pair.textContent =
    (isWindows ? '' : `chmod +x ${runner}\n`) +
    [
      `${runner} pair`,
      `--server ${location.origin}`,
      ...(location.origin === LOCAL_ORIGIN ? [`--local-login '${quotedUser}'`] : []),
      `--name ${setup.name.value}`,
      ...images.map(({ flag, inspect }) => `"${flag}=$(${inspect})"`),
      ...(setup.gpu.checked && !setup.gpu.disabled ? ['--gpu'] : [])
    ].join(lineBreak);
  setup.run.textContent = `${runner} run`;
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
  deviceSubmit.disabled = pendingPaths.has(`${DEVICES_PATH}/${deviceTarget?.id}`);
  deleteSubmit.disabled = pendingPaths.has(targetPath) || deleteName.value !== dialogTarget?.name;
}

function render() {
  let route = location.hash.slice(1);
  const isDevices = route === 'devices';
  const isWorkspace = Boolean(route) && route !== 'new' && !isDevices;
  if (workspaces && isWorkspace && !workspaces.some(({ id }) => id === route)) {
    history.replaceState(null, '', '#');
    route = '';
  }
  const selectedId = route && isWorkspace ? route : selected?.id;
  const previousId = selected?.id;
  selected = workspaces?.find(({ id }) => id === selectedId) ?? workspaces?.[0];
  if (selected?.id !== previousId) detail.error.textContent = '';

  const isLaunching = route === 'new' || (workspaces?.length === 0 && !isDevices);
  document.body.dataset.page = route ? 'content' : 'list';
  launch.root.hidden = !isLaunching;
  detail.root.hidden = isLaunching || isDevices || !selected;
  devicesPage.root.hidden = !isDevices;
  devicesPage.link.ariaCurrent = isDevices ? 'page' : null;
  page.listStatus.hidden = Boolean(workspaces?.length);
  if (workspaces) {
    setText(page.listStatus, 'No workspaces yet');
    renderList(workspaces);
  }
  if (selected) renderDetail(selected);
  renderDevices();
  renderPending();
  if (isDevices) document.title = 'My devices - Workspaces';
  else {
    document.title =
      route && !isLaunching && selected ? `${selected.name} - Workspaces` : 'Workspaces';
  }
}

/** @param {number} current */
async function refreshDevices(current) {
  try {
    const result = await request('GET', DEVICES_PATH);
    if (current !== revision) return;
    const loaded = /** @type {{ devices: Device[] }} */ (result).devices.sort((a, b) =>
      a.name.localeCompare(b.name)
    );
    if (!devices && loaded.length === 0) setup.root.open = true;
    devices = loaded;
  } catch (error) {
    if (current !== revision) return;
    devices = undefined;
    setText(devicesPage.status, `Can't load devices: ${getErrorMessage(error)}`);
  }
  render();
  if (!document.hidden) {
    deviceTimer = setTimeout(
      () => void refreshDevices(current),
      location.hash === '#devices' ? TRANSITION_REFRESH_MS : IDLE_REFRESH_MS
    );
  }
}

/** @param {number} current */
async function refreshWorkspaces(current) {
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
    workspaceTimer = setTimeout(
      () => void refreshWorkspaces(current),
      hasFailed || isChanging ? TRANSITION_REFRESH_MS : IDLE_REFRESH_MS
    );
  }
}

async function refresh() {
  clearTimeout(workspaceTimer);
  clearTimeout(deviceTimer);
  const current = ++revision;
  await Promise.all([refreshWorkspaces(current), refreshDevices(current)]);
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
 * @param {string[]} enabled
 * @param {Record<string, string>} deviceByTool
 */
function renderToolChoices(container, enabled, deviceByTool) {
  const shared = options?.tools ?? [];
  const offered = devices?.flatMap((device) => device.tools) ?? [];
  const names = new Set([...shared, ...offered, ...enabled, ...Object.keys(deviceByTool)]);
  container.replaceChildren(
    ...[...names].map((name) => {
      const { label, text, deviceText } = getTool(name);
      const isShared = shared.includes(name);
      const assigned = deviceByTool[name];
      const ids = new Set(
        devices?.filter((device) => device.tools.includes(name)).map((device) => device.id)
      );
      if (assigned) ids.add(assigned);

      const choice = cloneTemplate(page.toolChoice);
      const input = find(choice, 'input', HTMLInputElement);
      const description = find(choice, '.choice-text', HTMLElement);
      const field = find(choice, '.field', HTMLElement);
      const fieldLabel = find(field, 'label', HTMLLabelElement);
      const select = find(field, 'select', HTMLSelectElement);
      const hint = find(field, '.hint', HTMLElement);

      input.id = `${container.id}-${name}-enabled`;
      input.value = name;
      input.defaultChecked = enabled.includes(name);
      find(choice, '.choice-name', HTMLElement).textContent = label;
      select.id = `${container.id}-${name}`;
      hint.id = `${select.id}-hint`;
      select.setAttribute('aria-describedby', hint.id);
      select.required = !isShared;
      fieldLabel.htmlFor = select.id;
      fieldLabel.textContent = `Run ${label} on`;
      select.replaceChildren(
        new Option(isShared ? 'Shared cluster' : 'Choose a device', ''),
        ...[...ids].map((id) => {
          const isAssigned = id === assigned;
          return new Option(getDestination(id).label, id, isAssigned, isAssigned);
        })
      );

      const update = () => {
        field.hidden = select.disabled = !input.checked || ids.size === 0;
        hint.textContent = select.value && getDestination(select.value).text;
        const isRemoved = devices && select.value && !devices.some(({ id }) => id === select.value);
        select.setCustomValidity(
          isRemoved ? 'This device was removed. Choose where to run this tool.' : ''
        );
        if (!isShared && ids.size === 0) description.textContent = 'No longer available.';
        else description.textContent = isShared && !select.value ? text : (deviceText ?? text);
      };
      input.addEventListener('change', update);
      select.addEventListener('change', update);
      update();
      return choice;
    })
  );
}

/** @param {HTMLElement} container */
function refreshToolChoices(container) {
  const focusedId = container.contains(document.activeElement) && document.activeElement?.id;
  renderToolChoices(container, readTools(container), readDevices(container));
  if (focusedId) document.getElementById(focusedId)?.focus();
}

/** @param {HTMLElement} container */
function readTools(container) {
  return [...container.querySelectorAll('input')]
    .filter((input) => input.checked)
    .map((input) => input.value);
}

/** @param {HTMLElement} container */
function readDevices(container) {
  /** @type {Record<string, string>} */
  const deviceByTool = {};
  for (const choice of container.querySelectorAll('.tool-choice')) {
    const select = find(choice, 'select', HTMLSelectElement);
    if (select.value) deviceByTool[find(choice, 'input', HTMLInputElement).value] = select.value;
  }
  return deviceByTool;
}

/** @param {HTMLElement} container */
function readToolSettings(container) {
  const tools = readTools(container);
  const deviceByTool = Object.fromEntries(
    Object.entries(readDevices(container)).filter(([tool]) => tools.includes(tool))
  );
  return { tools, deviceByTool };
}

function renderToolMode() {
  const labels = options?.tools.map((tool) => getTool(tool).label).join(', ');
  launch.customTools.hidden = launch.customTools.disabled = launch.automaticTools.checked;
  if (launch.image.value.trim()) {
    launch.defaultTools.textContent = 'No tools, because you entered a custom image.';
  } else {
    launch.defaultTools.textContent = labels
      ? `Every tool on the shared cluster: ${labels}.`
      : 'No tools are on the shared cluster now.';
  }
}

function resetLaunchTools() {
  launch.automaticTools.checked = true;
  renderToolChoices(launch.tools, options?.tools ?? [], {});
  renderToolMode();
}

/** @param {Options} loaded */
function renderOptions(loaded) {
  page.user.textContent = `Signed in as ${loaded.user}`;
  setup.user.textContent = loaded.user;
  renderSetup();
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
  resetLaunchTools();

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
      ...(launch.automaticTools.checked ? {} : readToolSettings(launch.tools)),
      cpu: cpu && `${Math.round(cpu * 1000)}m`,
      memory: memory && `${Math.round(memory * 1024)}Mi`,
      storage: storage && `${storage}Gi`,
      hardware: launch.hardware.value,
      image: launch.image.value.trim() || undefined
    })
  );

  launch.name.value = '';
  launch.image.value = '';
  resetLaunchTools();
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

/** @param {Device} device */
function openDeviceDialog(device) {
  deviceTarget = { ...device };
  deviceTargetName.textContent = device.name;
  find(deviceDialog, '.error', HTMLElement).textContent = '';

  const uses = (workspaces ?? []).flatMap(({ name, tools, deviceByTool = {} }) => {
    const affected = tools.filter((tool) => deviceByTool[tool] === device.id);
    if (affected.length === 0) return [];
    const item = document.createElement('li');
    item.textContent = `${affected.map((tool) => getTool(tool).label).join(', ')} in ${name}`;
    return [item];
  });
  deviceUses.hidden = uses.length === 0;
  find(deviceUses, 'ul', HTMLElement).replaceChildren(...uses);
  renderPending();
  deviceDialog.showModal();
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
  renderToolChoices(toolChoices, selected.tools, selected.deviceByTool ?? {});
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
handleDialogSubmit(toolsDialog, 'PUT', '/tools', ({ resourceVersion }) => ({
  ...readToolSettings(toolChoices),
  resourceVersion
}));
handleDialogSubmit(keysDialog, 'PUT', '/keys', () => ({ publicKeys: readPublicKeys(newKeys) }));
handleDialogSubmit(deleteDialog, 'DELETE', '', ({ name }) => {
  deleteName.setCustomValidity(deleteName.value === name ? '' : `Type ${name} to confirm.`);
  return undefined;
});

deviceDialog.addEventListener('submit', (event) => {
  event.preventDefault();
  const target = deviceTarget;
  if (!target) return;

  const path = `${DEVICES_PATH}/${target.id}`;
  const isCurrent = () => deviceTarget === target;
  void submit(
    path,
    find(deviceDialog, '.error', HTMLElement),
    async () => {
      await request('DELETE', path);
      devices = devices?.filter(({ id }) => id !== target.id);
      render();
      if (!isCurrent()) return;
      deviceDialog.close();
      devicesPage.heading.focus();
    },
    isCurrent
  );
});

deleteName.addEventListener('input', renderPending);
setup.root.addEventListener('input', renderSetup);

launch.profiles.addEventListener('change', () => {
  applyProfile(find(launch.profiles, ':checked', HTMLInputElement).value);
});
launch.hardware.addEventListener('change', renderHardwareHint);
for (const input of document.querySelectorAll('[name="tool-mode"]')) {
  input.addEventListener('change', renderToolMode);
}
launch.image.addEventListener('input', renderToolMode);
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
  if (!devicesPage.root.hidden) {
    devicesPage.heading.focus();
    void refresh();
  } else (launch.root.hidden ? detail.name : launch.heading).focus();
});
document.addEventListener('visibilitychange', () => {
  if (!document.hidden) void refresh();
});

renderSetup();
render();
void loadOptions();
void refresh();
