/** @typedef {{ default: string, min: string, max: string }} Bounds */
/** @typedef {{ name: string, image: string, cpu: Bounds, memory: Bounds, storage: Bounds }} Profile */
/** @typedef {{ user: string, profiles: Profile[], hardware: string[], tools: string[], imageRegistries: string[] }} Options */
/**
 * @typedef {{
 *   id: string, name: string, tools: string[], online: boolean, pooled: boolean, costPerHour: number,
 *   slots: number, busy: number, rentalPreview?: RentalPreview
 * }} Device
 */
/** @typedef {{ maxSlots: number, pricePerHour: number, spareSlots: number }} RentalPreview */
/** @typedef {'cluster' | 'devices-or-cluster' | 'devices' | 'custom'} Placement */
/** @typedef {{ placements: HTMLElement, choices: HTMLElement, note: HTMLElement }} ToolForm */
/** @typedef {'starting' | 'running' | 'suspending' | 'suspended' | 'deleting'} State */
/**
 * @typedef {{
 *   id: string, resourceVersion: string, name: string, profile: string, image: string, cpu: string, memory: string,
 *   storage: string, hardware: string, createdAt: string, state: State, message: string,
 *   tools: string[], deviceByTool?: Record<string, string>, keys: { type: string, fingerprint: string }[],
 *   saveBrowser?: boolean, browserViewer?: boolean,
 *   ssh: { host: string, config: string, knownHosts: string }
 * }} Workspace
 */

const TRANSITION_REFRESH_MS = 3000;
const IDLE_REFRESH_MS = 30_000;
const COPIED_MS = 2000;
const WORKSPACES_PATH = '/api/workspaces';
const DEVICES_PATH = '/api/devices';
const OWNER_HEADER = 'Workspace-Owner';
const LOCAL_ORIGIN = 'http://localhost:18080';
const RENTAL_FEE_PERCENT = 15;
const DOLLARS = new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD' });
const DEVICE_TOOLS = ['js-check', 'blender', 'blender-gpu', 'video-frame'];

/** @type {Record<string, string>} */
const POOL_ROUTES = {
  'devices-or-cluster': 'My pool, then the shared cluster',
  devices: 'Only my pool'
};

/** @type {Record<string, number>} */
const UNITS_PER_WHOLE = { m: 1000, '': 1, Mi: 1024, Gi: 1 };

const PUBLIC_KEY_PATTERN = /^(ssh-|ecdsa-|sk-)\S+\s+AAAA\S+/;

/** @type {Record<string, { label: string, text: string }>} */
const PROFILES = {
  coding: { label: 'Coding', text: 'Git, GitHub CLI, Node.js and pnpm.' },
  web: {
    label: 'Web',
    text: 'Coding tools plus Playwright Core and an Ardia browser. Connect over CDP at http://localhost:9222.'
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
    deviceText: 'Renders a packed .blend file on an NVIDIA GPU.',
    command: 'sandbox-run blender-gpu scene.blend render.png'
  },
  'js-check': {
    label: 'JS check',
    text: 'Checks a JavaScript module for syntax errors without running it.',
    command: 'sandbox-run js-check module.mjs report.txt'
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

const missing = find(document, '#missing', HTMLElement);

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
  browser: find(document, '#detail-browser', HTMLElement),
  browserData: find(document, '#detail-browser-data', HTMLElement),
  keys: find(document, '#detail-keys', HTMLElement)
};

const launch = {
  root: find(document, '#launch', HTMLFormElement),
  heading: find(document, '#launch-heading', HTMLElement),
  optionsStatus: find(document, '#options-status', HTMLElement),
  fields: find(document, '#launch-fields', HTMLElement),
  profiles: find(document, '#profile-choices', HTMLElement),
  browser: find(document, '#launch-browser', HTMLFieldSetElement),
  privateBrowser: find(document, '#launch-browser-private', HTMLInputElement),
  savedBrowser: find(document, '#launch-browser-saved', HTMLInputElement),
  browserNote: find(document, '#launch-browser-note', HTMLElement),
  tools: find(document, '#launch-tools', HTMLElement),
  automaticTools: find(document, '#launch-tools-automatic', HTMLInputElement),
  defaultTools: find(document, '#launch-tools-default', HTMLElement),
  placements: find(document, '#launch-placements', HTMLElement),
  placementNote: find(document, '#launch-placement-note', HTMLElement),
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
  error: find(document, '#devices-error', HTMLElement),
  list: find(document, '#device-list', HTMLElement)
};

const setup = {
  root: find(document, '#setup', HTMLDetailsElement),
  os: find(document, '#setup-os', HTMLSelectElement),
  arch: find(document, '#setup-arch', HTMLSelectElement),
  name: find(document, '#setup-name', HTMLInputElement),
  slots: find(document, '#setup-slots', HTMLSelectElement),
  coding: find(document, '#setup-coding', HTMLInputElement),
  video: find(document, '#setup-video', HTMLInputElement),
  blender: find(document, '#setup-blender', HTMLInputElement),
  gpu: find(document, '#setup-gpu', HTMLInputElement),
  gpuChoice: find(document, '#setup-gpu-choice', HTMLElement),
  problem: find(document, '#setup-problem', HTMLElement),
  steps: find(document, '#setup-steps', HTMLElement),
  user: find(document, '#setup-user', HTMLElement),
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
const suspendBrowser = find(document, '#suspend-browser', HTMLElement);
const deleteBrowser = find(document, '#delete-browser', HTMLElement);
const suspendSubmit = find(suspendDialog, 'button:not([type])', HTMLButtonElement);
const toolsSubmit = find(toolsDialog, 'button:not([type])', HTMLButtonElement);
const keysSubmit = find(keysDialog, 'button:not([type])', HTMLButtonElement);
const deleteSubmit = find(deleteDialog, 'button:not([type])', HTMLButtonElement);
const deviceSubmit = find(deviceDialog, 'button:not([type])', HTMLButtonElement);

/** @type {ToolForm} */
const launchTools = {
  placements: launch.placements,
  choices: launch.tools,
  note: launch.placementNote
};
/** @type {ToolForm} */
const editTools = {
  placements: find(document, '#edit-placements', HTMLElement),
  choices: toolChoices,
  note: find(document, '#edit-placement-note', HTMLElement)
};

/** @type {Options | undefined} */
let options;
/** @type {Workspace[] | undefined} */
let workspaces;
/** @type {string | undefined} */
let selectedId;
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
/** @type {string | undefined} */
let owner;
let hasEnded = false;

/** @type {Set<string>} */
const pendingPaths = new Set();
/** @type {Map<string, string>} */
const problemById = new Map();

/** @param {unknown} error */
function getErrorMessage(error) {
  return error instanceof Error ? error.message : String(error);
}

/**
 * Removes everything the last user left on the page.
 * @param {string} message
 */
function endSession(message) {
  hasEnded = true;
  workspaces = undefined;
  history.replaceState(null, '', '#');
  document.title = 'Workspaces';
  page.refreshError.textContent = message;
  page.refreshError.hidden = false;
  document.body.replaceChildren(page.refreshError);
}

/**
 * @param {string} method
 * @param {string} path
 * @param {object} [body]
 * @returns {Promise<unknown>}
 */
async function send(method, path, body) {
  const response = await fetch(path, {
    method,
    headers: {
      ...(body && { 'Content-Type': 'application/json' }),
      ...(owner && { [OWNER_HEADER]: owner })
    },
    body: body && JSON.stringify(body)
  });
  if (hasEnded) return undefined;

  if (response.status === 401 || response.status === 403) {
    endSession(
      'This account was refused. Sign in to Tailscale with an invited account and reload.'
    );
    return undefined;
  }
  const user = response.headers.get(OWNER_HEADER);
  if (user && owner && user !== owner) {
    endSession('Another account signed in. Reloading.');
    location.reload();
    return undefined;
  }
  owner ??= user ?? undefined;

  if (response.status === 204) return undefined;
  if (response.headers.get('Content-Type') !== 'application/json') {
    throw new Error(`unexpected response with status ${response.status}`);
  }

  const result = /** @type {unknown} */ (await response.json());
  if (!response.ok) throw new Error(/** @type {{ error: string }} */ (result).error);
  return result;
}

/**
 * @param {string} method
 * @param {string} path
 * @param {object} [body]
 */
async function request(method, path, body) {
  try {
    return hasEnded ? undefined : await send(method, path, body);
  } finally {
    // NOTE: a caller that never resumes can't render, poll or submit for the last user.
    if (hasEnded) await new Promise(() => {});
  }
}

/** @param {string} quantity */
function parseQuantity(quantity) {
  const [, number, unit] = /^(\d+)([A-Za-z]*)$/.exec(quantity) ?? [];
  return Number(number) / UNITS_PER_WHOLE[unit];
}

/** @param {string} quantity */
function formatQuantity(quantity) {
  return String(Number(parseQuantity(quantity).toFixed(2)));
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

/** @param {string} tool */
function isClusterTool(tool) {
  return Boolean(options?.tools.includes(tool));
}

/** @param {string} route */
function isPinned(route) {
  return route !== '' && !Object.hasOwn(POOL_ROUTES, route);
}

/**
 * @param {string} route
 * @param {string} tool
 */
function getPoolText(route, tool) {
  if (!devices) return "Can't check your devices now.";
  const members = devices.filter((device) => device.pooled && device.tools.includes(tool));
  const online = members.filter((device) => device.online).map(({ name }) => name);
  if (online.length > 0) {
    return `Online now: ${online.join(', ')}. ${
      route === 'devices'
        ? 'If none has a free slot, runs fail. They never move to the shared cluster.'
        : 'If none has a free slot, runs use the shared cluster.'
    }`;
  }

  const problem =
    members.length > 0
      ? 'Every device in your pool that offers this tool is offline.'
      : 'No device in your pool offers this tool.';
  return route === 'devices'
    ? `${problem} Runs fail until one is online.`
    : `${problem} Runs use the shared cluster.`;
}

/**
 * @param {string} id
 * @param {string} tool
 */
function getDestination(id, tool) {
  if (!isPinned(id)) return { label: POOL_ROUTES[id], text: getPoolText(id, tool) };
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

/**
 * Keeps the elements of remaining keys in place, so an update never swallows a click or moves focus.
 * @param {HTMLElement} container
 * @param {string[]} keys
 * @param {(key: string) => HTMLElement} create
 */
function syncItems(container, keys, create) {
  const existing = [...container.querySelectorAll(':scope > [data-key]')].filter(
    (item) => item instanceof HTMLElement
  );
  const items = keys.map((key) => existing.find((item) => item.dataset.key === key) ?? create(key));
  for (const item of existing) {
    if (!items.includes(item)) item.remove();
  }
  for (const [index, item] of items.entries()) {
    item.dataset.key = keys[index];
    if (container.children[index] !== item) {
      container.insertBefore(item, container.children[index] ?? null);
    }
  }
  return items;
}

/** @param {Workspace[]} current */
function renderList(current) {
  const ids = current.map(({ id }) => id);
  const items = syncItems(page.list, ids, (id) => {
    const item = find(cloneTemplate(page.workspaceItem), 'li', HTMLElement);
    find(item, 'a', HTMLAnchorElement).href = `#${id}`;
    return item;
  });

  for (const [index, workspace] of current.entries()) {
    const item = items[index];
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
  }
}

/** @param {Workspace} workspace */
function renderTools({ tools, deviceByTool = {} }) {
  const destinations = tools.map(
    (name) => deviceByTool[name] && getDestination(deviceByTool[name], name)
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
  setText(detail.error, problemById.get(workspace.id) ?? '');
  detail.suspend.hidden = isSuspended || isDeleting;
  detail.resume.hidden = !isSuspended;
  detail.delete.hidden = isDeleting;
  detail.replaceKeys.hidden = isDeleting;
  detail.editTools.hidden = isDeleting;

  setText(detail.sshConfig, workspace.ssh.config);
  setText(detail.sshKnownHosts, workspace.ssh.knownHosts);
  setText(detail.sshCommand, `ssh ${workspace.ssh.host}`);
  setAllText('[data-ssh-host]', workspace.ssh.host);

  detail.browser.hidden = !workspace.browserViewer;
  setText(
    detail.browserData,
    workspace.saveBrowser
      ? 'Saved. Persistent cookies and site data survive a normal suspend. Session-only cookies end on exit. Browser downloads may stay on the cluster. Sign-ins can expire, and a crash can lose recent changes.'
      : 'Private. Every browser launch starts fresh. Cookies, sign-ins, history, tabs, site data and browser downloads last until the browser stops or you suspend this workspace.'
  );

  setText(detail.profile, getProfileLabel(workspace.profile));
  setText(detail.cpu, `${formatQuantity(workspace.cpu)} CPU`);
  setText(detail.memory, `${formatQuantity(workspace.memory)} GiB`);
  setText(detail.storage, `${formatQuantity(workspace.storage)} GiB`);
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
  devicesPage.list.hidden = !devices;
  if (!devices) return;
  setText(devicesPage.status, devices.length > 0 ? '' : 'No devices are paired yet.');

  const ids = devices.map(({ id }) => id);
  const items = syncItems(devicesPage.list, ids, (id) => {
    const item = find(cloneTemplate(page.deviceItem), 'li', HTMLElement);
    find(item, 'button', HTMLButtonElement).addEventListener('click', () => {
      const device = devices?.find((candidate) => candidate.id === id);
      if (device) openDeviceDialog(device);
    });
    handleDeviceSettings(find(item, 'form', HTMLFormElement), id);
    handleRental(find(item, '.rental', HTMLDetailsElement), id);
    return item;
  });

  for (const [index, device] of devices.entries()) {
    const item = items[index];
    const form = find(item, 'form', HTMLFormElement);
    const pooled = find(form, '[name="pooled"]', HTMLInputElement);
    const cost = find(form, '[name="cost"]', HTMLInputElement);
    const isSaving = pendingPaths.has(`${DEVICES_PATH}/${device.id}`);
    const state = device.online ? 'Online' : 'Offline';
    item.dataset.state = state.toLowerCase();
    find(item, 'use', SVGUseElement).setAttribute(
      'href',
      device.online ? '#icon-running' : '#icon-offline'
    );
    setText(find(item, 'strong', HTMLElement), device.name);
    setText(
      find(item, '.device-state', HTMLElement),
      `${state}, ${device.busy} ${device.busy === 1 ? 'job' : 'jobs'} including queued, ${device.slots} ${device.slots === 1 ? 'slot' : 'slots'}`
    );
    setText(
      find(item, '.hint', HTMLElement),
      device.tools.map((tool) => getTool(tool).label).join(', ')
    );
    setText(find(item, 'code', HTMLElement), device.id);

    form.ariaLabel = `${device.name} settings`;
    if (!isSaving) pooled.checked = device.pooled;
    setText(find(form, '.choice-text', HTMLElement), getPooledText(device));
    if (find(form, 'button', HTMLButtonElement).hidden) cost.value = String(device.costPerHour);
    find(item, 'button', HTMLButtonElement).ariaLabel = `Remove ${device.name}`;
    renderRental(find(item, '.rental', HTMLDetailsElement), device);
  }
}

/** @param {Device} device */
function getPooledText({ pooled, busy }) {
  if (pooled) return 'Takes jobs from tools set to your pool.';
  return busy > 0
    ? 'No new pool jobs start here. Jobs it already accepted still finish.'
    : 'Runs only tools you set to this device.';
}

/**
 * @param {HTMLFormElement} form
 * @param {string} id
 */
function handleDeviceSettings(form, id) {
  const pooled = find(form, '[name="pooled"]', HTMLInputElement);
  const cost = find(form, '[name="cost"]', HTMLInputElement);
  const save = find(form, 'button', HTMLButtonElement);
  const path = `${DEVICES_PATH}/${id}`;
  cost.id = `${id}-cost`;
  find(form, '.field label', HTMLLabelElement).htmlFor = cost.id;

  /** @param {{ pooled?: boolean, costPerHour?: number }} change */
  function saveSettings(change) {
    const device = devices?.find((candidate) => candidate.id === id);
    if (!device) return;
    const previous = { pooled: device.pooled, costPerHour: device.costPerHour };
    const settings = { ...previous, ...change };
    void submit(
      path,
      (problem) => {
        devicesPage.error.textContent = problem && `Can't change ${device.name}: ${problem}`;
      },
      async () => {
        await request('PUT', path, { ...settings, previous });
        devices = devices?.map((item) => (item.id === id ? { ...item, ...settings } : item));
        if (cost.valueAsNumber !== settings.costPerHour) return;
        if (document.activeElement === save) cost.focus();
        save.hidden = true;
      }
    );
  }

  pooled.addEventListener('click', (event) => {
    if (!devices || pendingPaths.has(path)) event.preventDefault();
  });
  pooled.addEventListener('change', () => saveSettings({ pooled: pooled.checked }));
  cost.addEventListener('input', () => {
    save.hidden = false;
  });
  form.addEventListener('submit', (event) => {
    event.preventDefault();
    saveSettings({ costPerHour: cost.valueAsNumber });
  });
}

/**
 * @param {HTMLDetailsElement} rental
 * @param {Device} device
 */
function renderRental(rental, device) {
  const { rentalPreview: preview, name } = device;
  const form = find(rental, 'form', HTMLFormElement);
  const price = find(form, '[name="price"]', HTMLInputElement);
  const limit = find(form, '[name="limit"]', HTMLSelectElement);
  const save = find(form, 'button', HTMLButtonElement);
  const clear = find(form, '[name="clear"]', HTMLButtonElement);
  form.ariaLabel = `${name} rental estimate`;

  if (preview) {
    const isPriceSaved = toCents(price) === preview.pricePerHour;
    const isLimitSaved = Number(limit.value) === preview.maxSlots;
    if (isPriceSaved && isLimitSaved) delete form.dataset.edited;
    else if (!form.dataset.edited) {
      price.value = (preview.pricePerHour / 100).toFixed(2);
      limit.value = String(preview.maxSlots);
    }
  }

  const summary = find(rental, 'summary', HTMLElement);
  const isSaved = Boolean(preview) && !form.dataset.edited;
  save.hidden = isSaved;
  setText(save, preview ? 'Save changes' : 'Show estimate');
  clear.hidden = !preview;

  find(rental, '.rental-quote', HTMLElement).hidden = !preview;
  if (!preview) {
    setText(find(summary, 'span', HTMLElement), 'Off');
    return;
  }

  const gross = preview.spareSlots * preview.pricePerHour;
  const fee = Math.round((gross * RENTAL_FEE_PERCENT) / 100);
  const net = DOLLARS.format((gross - fee) / 100);
  const quote = {
    spare: String(preview.spareSlots),
    rate: `Full hour at ${DOLLARS.format(preview.pricePerHour / 100)} per slot`,
    gross: DOLLARS.format(gross / 100),
    feeLabel: `Proposed platform fee (${RENTAL_FEE_PERCENT}%)`,
    fee: DOLLARS.format(fee / 100),
    net,
    reason: getSpareText(device, preview)
  };
  setText(find(summary, 'span', HTMLElement), `${net} an hour, not listed`);
  for (const [key, text] of Object.entries(quote)) {
    setText(find(rental, `[data-quote="${key}"]`, HTMLElement), text);
  }
}

/**
 * @param {Device} device
 * @param {RentalPreview} preview
 */
function getSpareText({ online, slots, busy }, { maxSlots, spareSlots }) {
  if (!online) return 'This device is offline, so no slots are spare.';
  if (slots === 1) {
    return 'This estimate leaves out one slot for your own jobs, and this device has only one.';
  }
  if (spareSlots === 0) {
    return 'Your own jobs are using or waiting for this device. This estimate also leaves out up to one unused slot for your next job.';
  }
  const limit = spareSlots === maxSlots ? ` Your limit is ${maxSlots}.` : '';
  return `${busy} of ${slots} slots in use. This estimate leaves out one more for your next job.${limit}`;
}

/** @param {HTMLInputElement} price */
function toCents(price) {
  return Math.round(price.valueAsNumber * 100);
}

/**
 * @param {HTMLDetailsElement} rental
 * @param {string} id
 */
function handleRental(rental, id) {
  const form = find(rental, 'form', HTMLFormElement);
  const price = find(form, '[name="price"]', HTMLInputElement);
  const limit = find(form, '[name="limit"]', HTMLSelectElement);
  const path = `${DEVICES_PATH}/${id}/rental-preview`;
  for (const input of [price, limit]) {
    input.id = `${id}-${input.name}`;
    find(/** @type {HTMLElement} */ (input.parentElement), 'label', HTMLLabelElement).htmlFor =
      input.id;
  }
  const device = devices?.find((candidate) => candidate.id === id);
  for (let count = 1; count <= (device?.slots ?? 0); count++) {
    limit.add(new Option(`Up to ${count} ${count === 1 ? 'slot' : 'slots'}`, String(count)));
  }

  form.addEventListener('input', () => {
    form.dataset.edited = 'true';
    find(form, 'button', HTMLButtonElement).hidden = false;
  });
  form.addEventListener('submit', (event) => {
    event.preventDefault();
    const settings = { maxSlots: Number(limit.value), pricePerHour: toCents(price) };
    void submit(
      path,
      (problem) => {
        devicesPage.error.textContent =
          problem && `Can't save the estimate for ${device?.name}: ${problem}`;
      },
      async () => {
        await request('PUT', path, settings);
      }
    );
  });
  find(form, '[name="clear"]', HTMLButtonElement).addEventListener('click', () => {
    void submit(
      path,
      (problem) => {
        devicesPage.error.textContent =
          problem && `Can't clear the estimate for ${device?.name}: ${problem}`;
      },
      async () => {
        await request('DELETE', path);
        delete form.dataset.edited;
      }
    );
  });
}

function renderDeviceUses() {
  const uses = (workspaces ?? []).flatMap(({ name, tools, deviceByTool = {} }) => {
    const affected = tools.filter((tool) => deviceByTool[tool] === deviceTarget?.id);
    return affected.length > 0
      ? [`${affected.map((tool) => getTool(tool).label).join(', ')} in ${name}`]
      : [];
  });
  deviceUses.hidden = uses.length === 0;
  find(deviceUses, 'ul', HTMLElement).replaceChildren(
    ...uses.map((use) => {
      const item = document.createElement('li');
      item.textContent = use;
      return item;
    })
  );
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
  } else if (!setup.coding.checked && !setup.video.checked && !setup.blender.checked) {
    problem = 'Choose JS check, Video frame or Blender.';
  }
  setText(setup.problem, problem);
  setup.steps.hidden = Boolean(problem);
  if (problem || !options) return;

  const file = `workspace-runner-${setup.os.value}-${setup.arch.value}${isWindows ? '.exe' : ''}`;
  const runner = isWindows ? `& "$HOME\\Downloads\\${file}"` : `~/Downloads/${file}`;
  const lineBreak = isWindows ? ' `\n  ' : ' \\\n  ';
  const images = [
    ...(setup.coding.checked ? [{ flag: '--coding-image', target: 'workspace-coding' }] : []),
    ...(setup.video.checked ? [{ flag: '--video-image', target: 'workspace-video' }] : []),
    ...(setup.blender.checked ? [{ flag: '--blender-image', target: 'sandbox-blender' }] : [])
  ].map(({ flag, target }) => ({ flag, target, tag: `localhost:12345/${target}:latest` }));
  const inspect = "docker image inspect --format '{{.Id}}'";
  const quotedUser = isWindows
    ? options.user.replaceAll(/['\u2018-\u201B]/g, '$&$&')
    : options.user.replaceAll("'", String.raw`'\''`);

  const check = `${inspect} ${images.map(({ tag }) => tag).join(' ')}`;
  const pair = [
    `${runner} pair`,
    `--server ${location.origin}`,
    ...(location.origin === LOCAL_ORIGIN ? [`--local-login '${quotedUser}'`] : []),
    `--name ${setup.name.value}`,
    ...(setup.slots.value === '1' ? [] : [`--slots ${setup.slots.value}`]),
    ...images.map(({ flag, tag }) => `"${flag}=$(${inspect} ${tag})"`),
    ...(setup.gpu.checked && !setup.gpu.disabled ? ['--gpu'] : [])
  ].join(lineBreak);

  setup.build.textContent = images
    .map(
      ({ target, tag }) =>
        `docker build -f packages/sandbox/Dockerfile --target ${target} -t ${tag} .`
    )
    .join('\n');
  setup.buildWindows.hidden = !isWindows;
  setup.download.href = `/api/downloads/${encodeURIComponent(file)}`;
  setup.download.textContent = `Download ${file}`;
  setup.unsigned.textContent = UNSIGNED_HINTS[setup.os.value];
  setAllText('[data-setup-shell]', isWindows ? 'PowerShell' : 'a terminal');
  setup.run.textContent = `${runner} run`;
  // NOTE: Windows PowerShell 5.1 has no &&. The check stops pairing from silently skipping a tool whose image is missing.
  setup.pair.textContent = isWindows
    ? `${check}\nif ($?) {\n  ${pair}\n  if ($?) { ${runner} run }\n}`
    : `${check} &&\nchmod +x ${runner} &&\n${pair} &&\n${runner} run`;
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

  for (const form of devicesPage.list.querySelectorAll('.rental form')) {
    const id = form.closest('li')?.dataset.key;
    const isPending = pendingPaths.has(`${DEVICES_PATH}/${id}/rental-preview`);
    for (const button of form.querySelectorAll('button')) {
      if (isPending && button === document.activeElement) {
        find(devicesPage.list, `[data-key="${id}"] .rental summary`, HTMLElement).focus();
      }
      button.disabled = isPending;
    }
  }

  const latest = workspaces?.find(({ id }) => id === dialogTarget?.id);
  const isStale = latest && latest.resourceVersion !== dialogTarget?.resourceVersion;
  for (const dialog of [suspendDialog, toolsDialog, keysDialog]) {
    const hasProblem = Boolean(find(dialog, '.error', HTMLElement).textContent);
    find(dialog, '.stale', HTMLElement).hidden = !isStale || !hasProblem;
  }
}

function render() {
  const route = location.hash.slice(1);
  const isDevices = route === 'devices';
  if (route && route !== 'new' && !isDevices) selectedId = route;
  else selectedId ??= workspaces?.[0]?.id;
  selected = workspaces?.find(({ id }) => id === selectedId);

  const isLaunching = route === 'new' || (workspaces?.length === 0 && !isDevices);
  document.body.dataset.page = route ? 'content' : 'list';
  launch.root.hidden = !isLaunching;
  detail.root.hidden = isLaunching || isDevices || !selected;
  missing.hidden = isLaunching || isDevices || !workspaces || Boolean(selected);
  devicesPage.root.hidden = !isDevices;
  devicesPage.link.ariaCurrent = isDevices ? 'page' : null;
  page.listStatus.hidden = Boolean(workspaces?.length);
  if (workspaces) setText(page.listStatus, 'No workspaces yet');
  renderList(workspaces ?? []);
  if (selected) renderDetail(selected);
  renderDevices();
  if (options) renderToolMode();
  if (toolsDialog.open) refreshToolChoices(toolChoices);
  if (deviceDialog.open) renderDeviceUses();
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

function closeDialogs() {
  for (const dialog of document.querySelectorAll('dialog')) dialog.close();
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
 * @param {(problem: string) => void} report
 * @param {() => Promise<void>} action
 */
async function submit(path, report, action) {
  if (pendingPaths.has(path)) return;
  pendingPaths.add(path);
  renderPending();
  report('');
  revision++;
  let problem = '';
  try {
    await action();
  } catch (error) {
    problem = getErrorMessage(error);
  }
  pendingPaths.delete(path);
  renderPending();
  if (problem) report(problem);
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

/** Goes back to Private whenever Saved isn't offered, so saving always takes a new choice. */
function renderBrowserChoice() {
  const isWeb = find(launch.profiles, ':checked', HTMLInputElement).value === 'web';
  const isCustomImage = Boolean(launch.image.value.trim());
  launch.browser.hidden = !isWeb;
  launch.savedBrowser.disabled = !isWeb || isCustomImage;
  if (launch.savedBrowser.disabled) launch.privateBrowser.checked = true;
  setText(
    launch.browserNote,
    isCustomImage ? 'Always private, because you entered a custom image.' : ''
  );
}

function renderHardwareHint() {
  launch.gpuHint.hidden = launch.hardware.value !== 'gpu';
}

/**
 * @param {string} name
 * @param {boolean} isEnabled
 * @param {string} assigned
 * @param {string} prefix
 */
function createToolChoice(name, isEnabled, assigned, prefix) {
  const choice = find(cloneTemplate(page.toolChoice), '.tool-choice', HTMLElement);
  const input = find(choice, 'input', HTMLInputElement);
  const field = find(choice, '.field', HTMLElement);
  const fieldLabel = find(field, 'label', HTMLLabelElement);
  const select = find(field, 'select', HTMLSelectElement);
  const hint = find(field, '.hint', HTMLElement);
  const { label } = getTool(name);

  input.id = `${prefix}-${name}-enabled`;
  input.value = name;
  input.defaultChecked = isEnabled;
  find(choice, '.choice-name', HTMLElement).textContent = label;
  select.id = `${prefix}-${name}`;
  hint.id = `${select.id}-hint`;
  select.setAttribute('aria-describedby', hint.id);
  select.add(new Option('', assigned, true, true));
  fieldLabel.htmlFor = select.id;
  fieldLabel.textContent = `Run ${label} on`;
  return choice;
}

/** @param {HTMLElement} choice */
function updateToolChoice(choice) {
  const input = find(choice, 'input', HTMLInputElement);
  const description = find(choice, '.choice-text', HTMLElement);
  const limit = find(choice, '.choice-limit', HTMLElement);
  const field = find(choice, '.field', HTMLElement);
  const select = find(field, 'select', HTMLSelectElement);
  const name = input.value;
  const { text, deviceText } = getTool(name);
  const isShared = isClusterTool(name);
  const isForDevices = DEVICE_TOOLS.includes(name);
  const assigned = select.value;
  const routes = new Set(
    Object.keys(POOL_ROUTES).filter((route) => isForDevices && (isShared || route === 'devices'))
  );
  for (const device of devices ?? []) {
    if (device.tools.includes(name)) routes.add(device.id);
  }
  if (assigned) routes.add(assigned);

  const places = [
    { id: '', label: isShared ? 'Shared cluster' : 'Choose where to run it' },
    ...[...routes].map((id) => ({ id, label: getDestination(id, name).label }))
  ];
  const rendered = JSON.stringify(places);
  if (select.dataset.rendered !== rendered) {
    select.dataset.rendered = rendered;
    select.replaceChildren(
      ...places.map(({ id, label }) => new Option(label, id, id === assigned, id === assigned))
    );
  }

  const isUnavailable = !isShared && routes.size === 0;
  const isRemoved = devices && isPinned(assigned) && !devices.some(({ id }) => id === assigned);
  let problem = '';
  if (isRemoved) problem = 'This device was removed. Choose where to run this tool.';
  else if (assigned === 'devices-or-cluster' && !isShared) {
    problem = 'The shared cluster no longer offers this tool. Choose where to run it.';
  }
  field.hidden = select.disabled = !input.checked || routes.size === 0;
  select.required = !isShared;
  select.setCustomValidity(problem);
  input.setCustomValidity(
    input.checked && isUnavailable ? 'This tool is no longer available. Turn it off.' : ''
  );
  setText(find(field, '.hint', HTMLElement), assigned && getDestination(assigned, name).text);
  if (isShared) setText(limit, isForDevices ? '' : 'Shared cluster only');
  else setText(limit, isForDevices ? 'Your devices only' : '');
  if (isUnavailable) setText(description, 'No longer available.');
  else setText(description, isShared && !assigned ? text : (deviceText ?? text));
}

/** @param {ToolForm} form */
function getPlacement({ placements }) {
  return /** @type {Placement} */ (find(placements, ':checked', HTMLInputElement).value);
}

/**
 * @param {ToolForm} form
 * @param {Placement} placement
 */
function setPlacement({ placements, note }, placement) {
  find(placements, `[value="${placement}"]`, HTMLInputElement).checked = true;
  note.textContent = '';
}

/**
 * Returns the route a placement gives a tool, or undefined if the tool can't run there.
 * @param {Placement} placement
 * @param {string} tool
 */
function getRoute(placement, tool) {
  const cluster = isClusterTool(tool) ? '' : undefined;
  if (placement === 'cluster') return cluster;
  if (!DEVICE_TOOLS.includes(tool)) return placement === 'devices' ? undefined : cluster;
  return placement === 'devices' || cluster === undefined ? 'devices' : 'devices-or-cluster';
}

/**
 * @param {string[]} tools
 * @param {Record<string, string>} deviceByTool
 * @returns {Placement}
 */
function findPlacement(tools, deviceByTool) {
  const placements = /** @type {Placement[]} */ (['cluster', 'devices', 'devices-or-cluster']);
  return (
    placements.find((placement) =>
      tools.every((tool) => getRoute(placement, tool) === (deviceByTool[tool] ?? ''))
    ) ?? 'custom'
  );
}

/**
 * @param {ToolForm} form
 * @param {boolean} shouldEnable
 */
function applyPlacement(form, shouldEnable) {
  const placement = getPlacement(form);
  const kept = [];
  const stopped = [];
  for (const choice of form.choices.querySelectorAll('.tool-choice')) {
    if (!(choice instanceof HTMLElement)) continue;
    const input = find(choice, 'input', HTMLInputElement);
    const select = find(choice, 'select', HTMLSelectElement);
    const { label } = getTool(input.value);
    if (input.checked && isPinned(select.value)) {
      kept.push(`${label} on ${getDestination(select.value, input.value).label}`);
      continue;
    }

    const route = getRoute(placement, input.value);
    if (input.checked && route === undefined) stopped.push(label);
    input.checked = route !== undefined && (shouldEnable || input.checked);
    select.value = route ?? '';
    updateToolChoice(choice);
  }

  const needed = placement === 'devices' ? 'the shared cluster' : 'your devices';
  form.note.textContent = [
    ...(stopped.length > 0
      ? [`Turned off, because only ${needed} can run it: ${stopped.join(', ')}.`]
      : []),
    ...(kept.length > 0 ? [`Kept where you set it: ${kept.join(', ')}.`] : [])
  ].join(' ');
}

/**
 * @param {ToolForm} form
 * @param {Event} event
 */
function handleToolChange(form, { target }) {
  const choice = target instanceof Element && target.closest('.tool-choice');
  if (!(choice instanceof HTMLElement)) return;
  const input = find(choice, 'input', HTMLInputElement);
  const select = find(choice, 'select', HTMLSelectElement);
  const placement = getPlacement(form);
  const route = getRoute(placement, input.value);

  if (target === select) input.checked = true;
  else if (placement !== 'custom' && !isPinned(select.value)) select.value = route ?? '';
  updateToolChoice(choice);
  if (!input.checked || select.value === route) return setPlacement(form, placement);

  setPlacement(form, 'custom');
  if (placement === 'devices' && !isPinned(select.value) && select.value !== 'devices') {
    form.note.textContent = `${getTool(input.value).label} can run on the shared cluster, so this is no longer only your pool.`;
  }
}

/**
 * @param {HTMLElement} container
 * @param {string[]} enabled
 * @param {Record<string, string>} deviceByTool
 */
function syncToolChoices(container, enabled, deviceByTool) {
  const shared = options?.tools ?? [];
  const offered = devices?.flatMap((device) => device.tools) ?? [];
  const names = new Set([
    ...shared,
    ...DEVICE_TOOLS,
    ...offered,
    ...enabled,
    ...Object.keys(deviceByTool)
  ]);
  const choices = syncItems(container, [...names], (name) =>
    createToolChoice(name, enabled.includes(name), deviceByTool[name] ?? '', container.id)
  );
  for (const choice of choices) updateToolChoice(choice);
}

/**
 * @param {HTMLElement} container
 * @param {string[]} [defaults]
 */
function refreshToolChoices(container, defaults = []) {
  syncToolChoices(container, [...defaults, ...readTools(container)], readDevices(container));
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
  const isCustomImage = Boolean(launch.image.value.trim());
  const shared = options?.tools ?? [];
  const labels = shared.map((tool) => getTool(tool).label).join(', ');
  const defaults = isCustomImage ? [] : shared;
  launch.customTools.hidden = launch.customTools.disabled = launch.automaticTools.checked;
  for (const input of launch.tools.querySelectorAll('input')) {
    input.defaultChecked = defaults.includes(input.value);
  }
  refreshToolChoices(launch.tools, defaults);

  if (isCustomImage) {
    setText(launch.defaultTools, 'No tools, because you entered a custom image.');
  } else {
    setText(
      launch.defaultTools,
      labels
        ? `Every tool on the shared cluster: ${labels}.`
        : 'No tools are on the shared cluster now.'
    );
  }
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
  renderBrowserChoice();
  renderToolMode();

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
  } else if (lines.length === 0) {
    problem = 'Paste at least one public key.';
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
      storage: storage && `${Math.round(storage * 1024)}Mi`,
      hardware: launch.hardware.value,
      image: launch.image.value.trim() || undefined,
      saveBrowser: launch.savedBrowser.checked || undefined
    })
  );

  launch.name.value = '';
  launch.image.value = '';
  launch.privateBrowser.checked = true;
  renderBrowserChoice();
  setPlacement(launchTools, 'cluster');
  launch.tools.replaceChildren();
  workspaces = [...(workspaces ?? []), created];
  if (location.hash === submittedHash) location.hash = created.id;
}

/**
 * @param {string} id
 * @param {string} problem
 */
function setProblem(id, problem) {
  problemById.set(id, problem);
  if (selected?.id === id) setText(detail.error, problem);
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
 * @param {string} verb
 * @param {(target: Workspace) => object | undefined} readBody
 */
function handleDialogSubmit(dialog, method, action, verb, readBody) {
  const form = find(dialog, 'form', HTMLFormElement);
  const errorElement = find(dialog, '.error', HTMLElement);
  form.addEventListener('submit', (event) => {
    event.preventDefault();
    const target = dialogTarget;
    if (!target) return;
    const body = readBody(target);
    if (!form.reportValidity()) return;

    const path = `${WORKSPACES_PATH}/${target.id}${action}`;
    void submit(
      path,
      (problem) => {
        const isShown = dialog.open && dialogTarget?.id === target.id;
        if (isShown) errorElement.textContent = problem;
        if (!isShown || !problem) setProblem(target.id, problem && `Can't ${verb}: ${problem}`);
      },
      async () => {
        const updated = /** @type {Workspace | undefined} */ (await request(method, path, body));
        if (updated) {
          workspaces = workspaces?.map((item) => (item.id === updated.id ? updated : item));
          render();
        }
        if (dialogTarget === target) dialog.close();
      }
    );
  });
}

/** @param {Device} device */
function openDeviceDialog(device) {
  deviceTarget = { ...device };
  deviceTargetName.textContent = device.name;
  find(deviceDialog, '.error', HTMLElement).textContent = '';
  renderDeviceUses();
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

detail.suspend.addEventListener('click', () => {
  suspendBrowser.hidden = selected?.profile !== 'web' || Boolean(selected.saveBrowser);
  openDialog(suspendDialog);
});
detail.editTools.addEventListener('click', () => {
  if (!selected || !options) return;
  toolChoices.replaceChildren();
  syncToolChoices(toolChoices, selected.tools, selected.deviceByTool ?? {});
  openDialog(toolsDialog);
  setPlacement(editTools, findPlacement(selected.tools, selected.deviceByTool ?? {}));
});
detail.replaceKeys.addEventListener('click', () => openDialog(keysDialog));
detail.delete.addEventListener('click', () => {
  deleteBrowser.hidden = !selected?.saveBrowser;
  openDialog(deleteDialog);
});
detail.resume.addEventListener('click', () => {
  if (!selected) return;
  const { id, resourceVersion } = selected;
  const path = `${WORKSPACES_PATH}/${id}/resume`;
  void submit(
    path,
    (problem) => setProblem(id, problem),
    async () => {
      await request('POST', path, { resourceVersion });
    }
  );
});

handleDialogSubmit(suspendDialog, 'POST', '/suspend', 'suspend', ({ resourceVersion }) => ({
  resourceVersion
}));
handleDialogSubmit(toolsDialog, 'PUT', '/tools', 'save tools', ({ resourceVersion }) => ({
  ...readToolSettings(toolChoices),
  resourceVersion
}));
handleDialogSubmit(keysDialog, 'PUT', '/keys', 'replace keys', ({ resourceVersion }) => ({
  publicKeys: readPublicKeys(newKeys),
  resourceVersion
}));
handleDialogSubmit(deleteDialog, 'DELETE', '', 'delete', ({ name }) => {
  deleteName.setCustomValidity(deleteName.value === name ? '' : `Type ${name} to confirm.`);
  return undefined;
});

deviceDialog.addEventListener('submit', (event) => {
  event.preventDefault();
  const target = deviceTarget;
  if (!target) return;

  const path = `${DEVICES_PATH}/${target.id}`;
  void submit(
    path,
    (problem) => {
      const isShown = deviceDialog.open && deviceTarget?.id === target.id;
      if (isShown) find(deviceDialog, '.error', HTMLElement).textContent = problem;
      if (!isShown || !problem) {
        devicesPage.error.textContent = problem && `Can't remove ${target.name}: ${problem}`;
      }
    },
    async () => {
      await request('DELETE', path);
      devices = devices?.filter(({ id }) => id !== target.id);
      render();
      if (deviceTarget !== target) return;
      deviceDialog.close();
      devicesPage.heading.focus();
    }
  );
});

for (const textarea of [launch.keys, newKeys]) {
  textarea.addEventListener('input', () => textarea.setCustomValidity(''));
}
deleteName.addEventListener('input', renderPending);
setup.root.addEventListener('input', renderSetup);

launch.profiles.addEventListener('change', () => {
  applyProfile(find(launch.profiles, ':checked', HTMLInputElement).value);
  renderBrowserChoice();
});
launch.hardware.addEventListener('change', renderHardwareHint);
launch.placements.addEventListener('change', () => {
  const placement = getPlacement(launchTools);
  setPlacement(launchTools, placement);
  if (placement !== 'cluster' && placement !== 'custom') applyPlacement(launchTools, true);
  renderToolMode();
});
editTools.placements.addEventListener('change', () => {
  const placement = getPlacement(editTools);
  setPlacement(editTools, placement);
  if (placement !== 'custom') applyPlacement(editTools, false);
});
for (const form of [launchTools, editTools]) {
  form.choices.addEventListener('change', (event) => handleToolChange(form, event));
}
launch.image.addEventListener('input', () => {
  renderBrowserChoice();
  renderToolMode();
});
launch.root.addEventListener('submit', (event) => {
  event.preventDefault();
  readPublicKeys(launch.keys);
  if (!launch.root.reportValidity()) return;
  void submit(
    WORKSPACES_PATH,
    (problem) => {
      launch.error.textContent = problem;
    },
    launchWorkspace
  );
});

for (const button of document.querySelectorAll('button[data-copy]')) {
  if (button instanceof HTMLButtonElement) {
    button.addEventListener('click', () => void copyText(button));
  }
}

globalThis.addEventListener('hashchange', () => {
  closeDialogs();
  if (!launch.root.hidden) launch.error.textContent = '';
  else if (!devicesPage.root.hidden) devicesPage.error.textContent = '';
  else if (selected) problemById.delete(selected.id);
  else selectedId = undefined;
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
