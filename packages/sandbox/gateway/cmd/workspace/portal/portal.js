/** @typedef {{ default: string, min: string, max: string }} Bounds */
/** @typedef {{ name: string, image: string, cpu: Bounds, memory: Bounds, storage: Bounds }} Profile */
/** @typedef {{ user: string, profiles: Profile[], hardware: string[], tools: string[], imageRegistries: string[] }} Options */
/**
 * @typedef {{
 *   id: string, name: string, tools: string[], online: boolean, pooled: boolean, costPerHour: number,
 *   slots: number, busy: number
 * }} Device
 */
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
/**
 * @typedef {{
 *   name: string, tool: string, phase: 'Pending' | 'Running' | 'Succeeded' | 'Failed' | 'Canceled', target: string,
 *   submittedAt: string, deadline: string, inputBytes: number, reason?: string, exitCode: number | null,
 *   startedAt?: string, finishedAt?: string, outputBytes?: number, outputSHA256?: string
 * }} Job
 */
/** @typedef {{ key: string, tool: string, target: string, seconds: number, file: File }} Submission */
/** @typedef {{ headers?: Record<string, string>, signal?: AbortSignal }} RequestOptions */

const TRANSITION_REFRESH_MS = 3000;
const IDLE_REFRESH_MS = 30_000;
const COPIED_MS = 2000;
const WORKSPACES_PATH = '/api/workspaces';
const DEVICES_PATH = '/api/devices';
const JOBS_PATH = '/api/jobs';
const OWNER_HEADER = 'Workspace-Owner';
const LOCAL_ORIGIN = 'http://localhost:18080';
const CLUSTER = 'cluster';
const COMMAND_TOOL = 'command';
const MAX_INPUT_BYTES = 256 * 1024 * 1024;
// NOTE: outlasts the server's own 10-minute limit, whose error says more.
const TRANSFER_TIMEOUT_MS = 11 * 60_000;
// NOTE: revoking a download's URL too soon can cancel it.
const SAVE_MS = 60_000;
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

/** @type {Record<string, { label: string, text: string, deviceText?: string, command: string, extension?: string }>} */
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
    command: 'sandbox-run blender-gpu scene.blend render.png',
    extension: '.png'
  },
  'js-check': {
    label: 'JS check',
    text: 'Checks a JavaScript module for syntax errors without running it.',
    command: 'sandbox-run js-check module.mjs report.txt',
    extension: '.txt'
  },
  'ml-gpu': {
    label: 'ML GPU',
    text: 'Runs a Python script on a shared NVIDIA GPU. Save the result to RUN_OUTPUT.',
    command: 'sandbox-run ml-gpu train.py model.pt'
  },
  'video-frame': {
    label: 'Video frame',
    text: 'Saves the first frame of a video as a PNG.',
    command: 'sandbox-run video-frame clip.mp4 frame.png',
    extension: '.png'
  }
};

/** @type {Record<string, string>} */
const HARDWARE = { standard: 'Standard', gpu: 'GPU' };

/** @type {Record<string, string>} */
const UNSIGNED_HINTS = {
  linux: '',
  darwin:
    "This download isn't signed. If macOS blocks it, open System Settings → Privacy & Security and choose Open Anyway.",
  windows: "This download isn't signed. If Windows blocks it, choose More info, then Run anyway."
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

/** @type {Record<Job['phase'], string>} */
const PHASE_ICONS = {
  Pending: 'changing',
  Running: 'running',
  Succeeded: 'check',
  Failed: 'failed',
  Canceled: 'offline'
};

/** @type {Record<string, string>} */
const JOB_REASONS = {
  CanceledByOwner: 'You canceled it.',
  CommandFailed: 'The program returned an error.',
  DeadlineExceeded: 'It reached its time limit.',
  DeviceLost: 'The device stopped responding.',
  DeviceOffline: 'The device went offline before the job started.',
  DeviceRemoved: 'The device was removed.',
  OOMKilled: 'It ran out of memory.',
  OutputMissing: 'It ended without a result.',
  Unschedulable: 'No worker is free yet.',
  WorkerLost: 'Its worker was lost.',
  WorkerNotStarted: "Its worker didn't start."
};

class RequestError extends Error {
  /**
   * @param {string} message
   * @param {number} status
   */
  constructor(message, status) {
    super(message);
    this.status = status;
  }
}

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
  deviceItem: find(document, '#device-item', HTMLTemplateElement),
  jobItem: find(document, '#job-item', HTMLTemplateElement)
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

const jobsPage = {
  root: find(document, '#jobs', HTMLElement),
  link: find(document, '#jobs-link', HTMLAnchorElement),
  heading: find(document, '#jobs-heading', HTMLElement),
  status: find(document, '#jobs-status', HTMLElement),
  list: find(document, '#job-list', HTMLElement)
};

const jobForm = {
  root: find(document, '#job-form', HTMLFormElement),
  status: find(document, '#job-form-status', HTMLElement),
  fields: find(document, '#job-fields', HTMLElement),
  tool: find(document, '#job-tool', HTMLSelectElement),
  toolHint: find(document, '#job-tool-hint', HTMLElement),
  target: find(document, '#job-target', HTMLSelectElement),
  targetHint: find(document, '#job-target-hint', HTMLElement),
  file: find(document, '#job-file', HTMLInputElement),
  minutes: find(document, '#job-minutes', HTMLInputElement),
  error: find(document, '#job-error', HTMLElement),
  submit: find(document, '#job-submit', HTMLButtonElement),
  startOver: find(document, '#job-start-over', HTMLButtonElement)
};

const cli = {
  root: find(document, '#cli', HTMLDetailsElement),
  os: find(document, '#cli-os', HTMLSelectElement),
  arch: find(document, '#cli-arch', HTMLSelectElement),
  steps: find(document, '#cli-steps', HTMLElement),
  download: find(document, '#cli-download', HTMLAnchorElement),
  unsigned: find(document, '#cli-unsigned', HTMLElement),
  setupStep: find(document, '#cli-setup-step', HTMLElement),
  setup: find(document, '#cli-setup', HTMLElement),
  run: find(document, '#cli-run', HTMLElement),
  tool: find(document, '#cli-tool', HTMLElement)
};

const suspendDialog = find(document, '#suspend-dialog', HTMLDialogElement);
const toolsDialog = find(document, '#tools-dialog', HTMLDialogElement);
const keysDialog = find(document, '#keys-dialog', HTMLDialogElement);
const deleteDialog = find(document, '#delete-dialog', HTMLDialogElement);
const deviceDialog = find(document, '#device-dialog', HTMLDialogElement);
const jobDialog = find(document, '#job-dialog', HTMLDialogElement);
const jobTargetName = find(document, '#job-target-name', HTMLElement);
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
const jobDeleteSubmit = find(jobDialog, 'button:not([type])', HTMLButtonElement);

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
/** @type {Job[] | undefined} */
let jobs;
/** @type {string | undefined} */
let jobTarget;
/**
 * The job being sent, or one whose reply was lost. Sending it again uses the same key, which can't start a second job
 * while the first one's record exists.
 * @type {Submission | undefined}
 */
let submission;
/** @type {string | undefined} */
let downloadingJob;
/** @type {ReturnType<typeof setTimeout> | undefined} */
let workspaceTimer;
/** @type {ReturnType<typeof setTimeout> | undefined} */
let deviceTimer;
/** @type {ReturnType<typeof setTimeout> | undefined} */
let jobTimer;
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
 * @param {RequestOptions} [requestOptions]
 * @returns {Promise<unknown>}
 */
async function send(method, path, body, { headers, signal } = {}) {
  const isFile = body instanceof File;
  const response = await fetch(path, {
    method,
    headers: {
      ...(body && { 'Content-Type': isFile ? 'application/octet-stream' : 'application/json' }),
      ...headers,
      ...(owner && { [OWNER_HEADER]: owner })
    },
    body: isFile ? body : body && JSON.stringify(body),
    signal
  });
  if (hasEnded) return undefined;

  const user = response.headers.get(OWNER_HEADER);
  // NOTE: the gateway also answers 403, such as for an empty pool, but only an accepted account gets this header.
  if (!user && (response.status === 401 || response.status === 403)) {
    endSession(
      'This account was refused. Sign in to Tailscale with an invited account and reload.'
    );
    return undefined;
  }
  if (user && owner && user !== owner) {
    endSession('Another account signed in. Reloading.');
    location.reload();
    return undefined;
  }
  owner ??= user ?? undefined;

  if (response.status === 204) return undefined;
  if (response.ok && response.headers.get('Content-Type') === 'text/plain; charset=utf-8') {
    return response.text();
  }
  if (response.ok && response.headers.get('Content-Type') === 'application/octet-stream') {
    return response.blob();
  }
  if (response.headers.get('Content-Type') !== 'application/json') {
    throw new Error(`unexpected response with status ${response.status}`);
  }

  const result = /** @type {unknown} */ (await response.json());
  if (!response.ok) {
    throw new RequestError(/** @type {{ error: string }} */ (result).error, response.status);
  }
  return result;
}

/**
 * @param {string} method
 * @param {string} path
 * @param {object} [body]
 * @param {RequestOptions} [requestOptions]
 */
async function request(method, path, body, requestOptions) {
  try {
    return hasEnded ? undefined : await send(method, path, body, requestOptions);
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

/**
 * Offers the given choices and keeps the current one only while it is among them.
 * @param {HTMLSelectElement} select
 * @param {{ id: string, label: string }[]} choices
 */
function syncSelect(select, choices) {
  const rendered = JSON.stringify(choices);
  if (select.dataset.rendered === rendered) return;
  const current = select.value;
  select.dataset.rendered = rendered;
  select.replaceChildren(
    ...choices.map(({ id, label }) => new Option(label, id, id === current, id === current))
  );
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
    const save = find(form, 'button', HTMLButtonElement);
    if (cost.valueAsNumber === device.costPerHour) save.hidden = true;
    if (save.hidden) cost.value = cost.defaultValue = String(device.costPerHour);
    find(item, 'button', HTMLButtonElement).ariaLabel = `Remove ${device.name}`;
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
  async function saveSettings(change) {
    const device = devices?.find((candidate) => candidate.id === id);
    if (!device) return;
    const isCostChange = change.costPerHour !== undefined;
    // NOTE: defaultValue keeps the cost this edit started from, so a refresh can't hide a newer one.
    const previous = {
      pooled: device.pooled,
      costPerHour: isCostChange ? Number(cost.defaultValue) : device.costPerHour
    };
    const settings = { ...previous, ...change };
    let problem = '';
    await submit(
      path,
      (message) => {
        problem = message;
        devicesPage.error.textContent = problem && `Can't change ${device.name}: ${problem}`;
      },
      async () => {
        await request('PUT', path, { ...settings, previous });
        devices = devices?.map((item) => (item.id === id ? { ...item, ...settings } : item));
        if (isCostChange) cost.defaultValue = String(settings.costPerHour);
        if (cost.valueAsNumber !== settings.costPerHour) return;
        if (document.activeElement === save) cost.focus();
        save.hidden = true;
      }
    );

    const latest = devices?.find((candidate) => candidate.id === id)?.costPerHour;
    if (!problem || !isCostChange || save.hidden) return;
    if (latest === undefined || latest === previous.costPerHour) return;
    cost.defaultValue = String(latest);
    devicesPage.error.textContent = `Can't change ${device.name}: the saved cost is now ${latest}. Save again to replace it.`;
  }

  pooled.addEventListener('click', (event) => {
    if (!devices || pendingPaths.has(path)) event.preventDefault();
  });
  pooled.addEventListener('change', () => void saveSettings({ pooled: pooled.checked }));
  cost.addEventListener('input', () => {
    save.hidden = false;
  });
  form.addEventListener('submit', (event) => {
    event.preventDefault();
    void saveSettings({ costPerHour: cost.valueAsNumber });
  });
}

/** @param {number} bytes */
function formatBytes(bytes) {
  if (bytes < 1024) return `${bytes} ${bytes === 1 ? 'byte' : 'bytes'}`;
  return bytes < 1024 ** 2
    ? `${(bytes / 1024).toFixed(1)} KiB`
    : `${(bytes / 1024 ** 2).toFixed(1)} MiB`;
}

/** @param {string} time */
function formatTime(time) {
  return new Date(time).toLocaleString([], { dateStyle: 'medium', timeStyle: 'medium' });
}

/** @param {string} tool */
function getJobLabel(tool) {
  return tool === COMMAND_TOOL ? 'Program' : getTool(tool).label;
}

/** @param {string} target */
function getPlaceLabel(target) {
  if (target === CLUSTER) return 'Shared cluster';
  const device = devices?.find(({ id }) => id === target);
  return device?.name ?? (devices ? `Removed device ${target}` : target);
}

/** @param {Job} job */
function isActiveJob({ phase }) {
  return phase === 'Pending' || phase === 'Running';
}

/** @param {Job} job */
function getJobFacts(job) {
  const reason = job.phase === 'Succeeded' ? undefined : job.reason;
  const facts = [
    {
      label: 'Status',
      value: job.exitCode === null ? job.phase : `${job.phase} with exit code ${job.exitCode}`
    },
    {
      label: 'Reason',
      value: reason && (JOB_REASONS[reason] ? `${JOB_REASONS[reason]} (${reason})` : reason)
    },
    { label: 'Placed on', value: getPlaceLabel(job.target) },
    { label: 'Submitted', value: formatTime(job.submittedAt) },
    { label: 'Started', value: job.startedAt && formatTime(job.startedAt) },
    { label: 'Finished', value: job.finishedAt && formatTime(job.finishedAt) },
    { label: 'Deadline', value: formatTime(job.deadline) },
    { label: 'Input', value: formatBytes(job.inputBytes) },
    {
      label: 'Result',
      value: job.outputBytes === undefined ? undefined : formatBytes(job.outputBytes)
    },
    { label: 'Result SHA-256', value: job.outputSHA256, isCode: true },
    { label: 'Job name', value: job.name, isCode: true }
  ];
  return facts.filter(({ value }) => value);
}

/**
 * @param {HTMLElement} item
 * @param {string} selector
 * @param {string} text
 */
function setJobAction(item, selector, text) {
  const button = find(item, selector, HTMLButtonElement);
  setText(button, text);
  button.ariaLabel = `${text} ${item.dataset.key}`;
  return button;
}

/** @param {string} name */
function createJobItem(name) {
  const item = find(cloneTemplate(page.jobItem), 'li', HTMLElement);
  const error = find(item, '.error', HTMLElement);
  const path = `${JOBS_PATH}/${name}`;
  find(item, '.job-download', HTMLButtonElement).addEventListener(
    'click',
    () => void downloadResult(item, name)
  );
  find(item, '.job-logs', HTMLElement).ariaLabel = `Logs of ${name}`;
  find(item, '.job-show-logs', HTMLButtonElement).addEventListener(
    'click',
    () => void showJobLogs(item, path)
  );
  find(item, '.job-cancel', HTMLButtonElement).addEventListener(
    'click',
    () =>
      void submit(
        `${path}/cancel`,
        (problem) => {
          error.textContent = problem && `Can't confirm the cancellation: ${problem}`;
        },
        async () => {
          await request('POST', `${path}/cancel`);
        }
      )
  );
  find(item, '.job-delete', HTMLButtonElement).addEventListener('click', () => openJobDialog(name));
  return item;
}

/**
 * @param {HTMLElement} item
 * @param {Job} job
 */
function renderJob(item, job) {
  const isActive = isActiveJob(job);
  const cancel = find(item, '.job-cancel', HTMLButtonElement);
  item.dataset.state = job.phase.toLowerCase();
  find(item, 'use', SVGUseElement).setAttribute('href', `#icon-${PHASE_ICONS[job.phase]}`);
  setText(find(item, '.item-name', HTMLElement), getJobLabel(job.tool));
  setText(
    find(item, '.item-meta', HTMLElement),
    `${job.phase}, ${getPlaceLabel(job.target)}, ${formatTime(job.submittedAt)}`
  );

  find(item, '.job-download', HTMLElement).hidden = job.phase !== 'Succeeded';
  find(item, '.job-show-logs', HTMLElement).hidden =
    isActive || job.tool !== COMMAND_TOOL || (job.exitCode !== 0 && job.reason !== 'CommandFailed');
  find(item, '.job-delete', HTMLElement).hidden = isActive;
  if (!isActive && document.activeElement === cancel) find(item, 'summary', HTMLElement).focus();
  cancel.hidden = !isActive;

  const facts = getJobFacts(job);
  const rendered = JSON.stringify(facts);
  if (item.dataset.rendered === rendered) return;
  item.dataset.rendered = rendered;
  find(item, 'dl', HTMLElement).replaceChildren(
    ...facts.flatMap(({ label, value = '', isCode }) => {
      const term = document.createElement('dt');
      const description = document.createElement('dd');
      const text = document.createElement(isCode ? 'code' : 'span');
      term.textContent = label;
      text.textContent = value;
      description.append(text);
      return [term, description];
    })
  );
}

function renderJobs() {
  if (!jobs) return;
  const names = jobs.map(({ name }) => name);
  const items = syncItems(jobsPage.list, names, createJobItem);
  for (const [index, job] of jobs.entries()) renderJob(items[index], job);

  if (jobDialog.open && jobTarget && !names.includes(jobTarget)) {
    jobDialog.close();
    jobsPage.heading.focus();
  }
}

/** Offers only tools and places that can take a job now, and never picks a place on its own. */
function renderJobForm() {
  if (submission) return;
  const offered = [...(options?.tools ?? []), ...(devices ?? []).flatMap(({ tools }) => tools)];
  const tools = [...new Set(offered)].filter((tool) => tool !== COMMAND_TOOL);
  syncSelect(jobForm.tool, [
    { id: '', label: 'Choose a tool' },
    ...tools.map((id) => ({ id, label: getTool(id).label }))
  ]);

  const tool = jobForm.tool.value;
  const isShared = isClusterTool(tool);
  const pools = Object.keys(POOL_ROUTES).filter(
    (route) => DEVICE_TOOLS.includes(tool) && (isShared || route === 'devices')
  );
  const members = (devices ?? []).filter((device) => device.tools.includes(tool));
  syncSelect(jobForm.target, [
    { id: '', label: tool ? 'Choose where to run it' : 'Choose a tool first' },
    ...(isShared ? [{ id: CLUSTER, label: 'Shared cluster' }] : []),
    ...[...pools, ...members.map(({ id }) => id)].map((id) => ({
      id,
      label: getDestination(id, tool).label
    }))
  ]);

  const target = jobForm.target.value;
  const isOnDevice = target !== '' && target !== CLUSTER;
  const { text, deviceText } = getTool(tool);
  setText(jobForm.toolHint, isOnDevice ? (deviceText ?? text) : text);
  if (isOnDevice) setText(jobForm.targetHint, getDestination(target, tool).text);
  else setText(jobForm.targetHint, target && 'Runs in a new sandbox. It never uses your devices.');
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

/**
 * @param {string} user
 * @param {boolean} isWindows
 */
function getServerFlags(user, isWindows) {
  const quotedUser = isWindows
    ? user.replaceAll(/['\u2018-\u201B]/g, '$&$&')
    : user.replaceAll("'", String.raw`'\''`);
  return [
    `--server ${location.origin}`,
    ...(location.origin === LOCAL_ORIGIN ? [`--local-login '${quotedUser}'`] : [])
  ];
}

function renderCli() {
  if (!options) return;
  const isWindows = cli.os.value === 'windows';
  const file = `compute-${cli.os.value}-${cli.arch.value}${isWindows ? '.exe' : ''}`;
  const flags = getServerFlags(options.user, isWindows).join(' ');
  const compute = isWindows ? `& "$HOME\\Downloads\\${file}" ${flags}` : 'compute';
  const job = isWindows ? '$job' : '"$job"';

  /**
   * @param {string} submitCommand
   * @param {string[]} next
   */
  function formatExample(submitCommand, ...next) {
    return isWindows
      ? [
          `$job = ${compute} ${submitCommand}`,
          ...next.map((command) => `if ($LASTEXITCODE -eq 0) { ${compute} ${command} }`)
        ].join('\n')
      : [`job="$(compute ${submitCommand})"`, ...next.map((command) => `compute ${command}`)].join(
          ' &&\n'
        );
  }

  cli.download.href = `/api/downloads/${file}`;
  cli.download.textContent = `Download ${file}`;
  cli.unsigned.textContent = UNSIGNED_HINTS[cli.os.value];
  cli.setupStep.hidden = isWindows;
  cli.setup.textContent = `chmod +x ~/Downloads/${file}\ncompute() { ~/Downloads/${file} ${flags} "$@"; }`;
  cli.run.textContent = formatExample('run --git HEAD --timeout 10m -- node --test', `wait ${job}`);
  cli.tool.textContent = formatExample(
    'tool --target cluster --timeout 10m video-frame clip.mp4',
    `wait ${job}`,
    `output ${job} frame.png`
  );
  cli.steps.hidden = false;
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

  const check = `${inspect} ${images.map(({ tag }) => tag).join(' ')}`;
  const pair = [
    `${runner} pair`,
    ...getServerFlags(options.user, isWindows),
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

  const isUploading = pendingPaths.has(JOBS_PATH);
  jobForm.fields.inert = Boolean(submission);
  jobForm.submit.disabled = !options || isUploading;
  setText(jobForm.submit, submission && !isUploading ? 'Send again' : 'Submit job');
  jobForm.startOver.hidden = !submission || isUploading;
  jobDeleteSubmit.disabled = pendingPaths.has(`${JOBS_PATH}/${jobTarget}`);
  for (const item of jobsPage.list.children) {
    if (!(item instanceof HTMLElement)) continue;
    const isCanceling = pendingPaths.has(`${JOBS_PATH}/${item.dataset.key}/cancel`);
    const isDeleting = pendingPaths.has(`${JOBS_PATH}/${item.dataset.key}`);
    const isDownloading = downloadingJob === item.dataset.key;
    setJobAction(item, '.job-show-logs', 'Show logs');
    setJobAction(item, '.job-cancel', isCanceling ? 'Canceling' : 'Cancel job');
    setJobAction(item, '.job-delete', 'Delete').disabled = Boolean(submission) || isDownloading;
    setJobAction(
      item,
      '.job-download',
      isDownloading ? 'Downloading' : 'Download result'
    ).disabled = isDeleting || (Boolean(downloadingJob) && !isDownloading);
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
  const isJobs = route === 'jobs';
  const isOtherPage = isDevices || isJobs;
  if (route && route !== 'new' && !isOtherPage) selectedId = route;
  else selectedId ??= workspaces?.[0]?.id;
  selected = workspaces?.find(({ id }) => id === selectedId);

  const isLaunching = route === 'new' || (workspaces?.length === 0 && !isOtherPage);
  document.body.dataset.page = route ? 'content' : 'list';
  launch.root.hidden = !isLaunching;
  detail.root.hidden = isLaunching || isOtherPage || !selected;
  missing.hidden = isLaunching || isOtherPage || !workspaces || Boolean(selected);
  devicesPage.root.hidden = !isDevices;
  devicesPage.link.ariaCurrent = isDevices ? 'page' : null;
  jobsPage.root.hidden = !isJobs;
  jobsPage.link.ariaCurrent = isJobs ? 'page' : null;
  page.listStatus.hidden = Boolean(workspaces?.length);
  if (workspaces) setText(page.listStatus, 'No workspaces yet');
  renderList(workspaces ?? []);
  if (selected) renderDetail(selected);
  renderDevices();
  renderJobs();
  renderJobForm();
  if (options) renderToolMode();
  if (toolsDialog.open) refreshToolChoices(toolChoices);
  if (deviceDialog.open) renderDeviceUses();
  renderPending();
  if (isDevices) document.title = 'My devices - Workspaces';
  else if (isJobs) document.title = 'Jobs - Workspaces';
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
async function refreshJobs(current) {
  if (jobsPage.root.hidden) return;
  let hasFailed = false;
  try {
    const result = await request('GET', JOBS_PATH);
    if (current !== revision) return;
    jobs = /** @type {{ jobs: Job[] }} */ (result).jobs;
    setText(jobsPage.status, jobs.length > 0 ? '' : 'No jobs yet.');
  } catch (error) {
    if (current !== revision) return;
    hasFailed = true;
    setText(jobsPage.status, `Can't refresh jobs: ${getErrorMessage(error)}`);
  }
  render();
  if (!document.hidden) {
    jobTimer = setTimeout(
      () => void refreshJobs(current),
      hasFailed || jobs?.some(isActiveJob) ? TRANSITION_REFRESH_MS : IDLE_REFRESH_MS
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
  clearTimeout(jobTimer);
  const current = ++revision;
  await Promise.all([refreshWorkspaces(current), refreshDevices(current), refreshJobs(current)]);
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
  syncSelect(select, places);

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
  renderCli();
  renderJobForm();
  jobForm.status.textContent = '';
  jobForm.fields.hidden = false;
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
    const problem = `${getErrorMessage(error)}. Reload the page to try again.`;
    launch.optionsStatus.textContent = `Can't load profiles: ${problem}`;
    jobForm.status.textContent = `Can't load tools: ${problem}`;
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
  // NOTE: a copy, so a late reply can tell this opening of the dialog from an earlier one.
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

/**
 * Reports whether the answer to a first submission proves that its job didn't start. A 409 means that an earlier copy
 * of it already arrived.
 * @param {unknown} error
 */
function isRefused(error) {
  if (!(error instanceof RequestError) || error.status === 409) return false;
  return error.status < 500 || error.status === 503 || error.status === 507;
}

async function submitJob() {
  if (pendingPaths.has(JOBS_PATH)) return;
  const isRepeat = Boolean(submission);
  const [file] = jobForm.file.files ?? [];
  submission ??= {
    key: crypto.randomUUID().replaceAll('-', ''),
    tool: jobForm.tool.value,
    target: jobForm.target.value,
    seconds: jobForm.minutes.valueAsNumber * 60,
    file
  };
  const current = submission;
  // NOTE: not submit(), which pauses every refresh until the upload ends.
  pendingPaths.add(JOBS_PATH);
  renderPending();
  jobForm.error.textContent = '';
  jobForm.status.textContent = `Uploading ${current.file.name} (${formatBytes(current.file.size)}). Keep this page open.`;

  let status = '';
  try {
    const { name } = /** @type {Job} */ (
      await request('POST', `${JOBS_PATH}/${current.tool}`, current.file, {
        headers: {
          'Idempotency-Key': current.key,
          'X-Compute-Target': current.target,
          'X-Compute-Timeout-Seconds': String(current.seconds)
        },
        signal: AbortSignal.timeout(TRANSFER_TIMEOUT_MS)
      })
    );
    submission = undefined;
    jobForm.file.value = '';
    status = `Submitted ${name}.`;
  } catch (error) {
    const problem = getErrorMessage(error);
    if (!isRepeat && isRefused(error)) {
      submission = undefined;
      jobForm.error.textContent = `The job didn't start: ${problem}`;
    } else {
      jobForm.error.textContent = `Can't tell whether the job started: ${problem}. Choose Send again to repeat this exact job with the same key. That can't start a second job while the first one's record exists, so you can't delete jobs here until this is settled. Reloading this page forgets the key. Start over only to submit a different job.`;
    }
  }
  pendingPaths.delete(JOBS_PATH);
  jobForm.status.textContent = status;
  renderPending();
  await refresh();
}

/** @param {string} logs */
function cleanLogs(logs) {
  const [first, ...rest] = logs.split('\u001B');
  return [first, ...rest.map((part) => part.replace(/^\[[0-?]*[ -/]*[@-~]/, ''))]
    .join('')
    .replaceAll(/\r\n?/g, '\n')
    .replaceAll(/[^\P{C}\n\t]/gu, '\uFFFD');
}

/**
 * @param {HTMLElement} item
 * @param {string} path
 */
async function showJobLogs(item, path) {
  const error = find(item, '.error', HTMLElement);
  const output = find(item, '.job-logs', HTMLElement);
  error.textContent = '';
  try {
    const logs = /** @type {string} */ (await request('GET', `${path}/logs`));
    output.textContent = cleanLogs(logs) || 'The program printed nothing.';
    output.hidden = false;
    output.focus();
  } catch (problem) {
    error.textContent = `Can't show logs: ${getErrorMessage(problem)}`;
  }
}

/**
 * @param {HTMLElement} item
 * @param {string} name
 */
async function downloadResult(item, name) {
  const job = jobs?.find((candidate) => candidate.name === name);
  if (!job || downloadingJob) return;
  const error = find(item, '.error', HTMLElement);
  error.textContent = '';
  downloadingJob = name;
  renderPending();
  try {
    const result = /** @type {Blob} */ (
      await request('GET', `${JOBS_PATH}/${name}/output`, undefined, {
        signal: AbortSignal.timeout(TRANSFER_TIMEOUT_MS)
      })
    );
    const digest = new Uint8Array(
      await crypto.subtle.digest('SHA-256', await result.arrayBuffer())
    );
    const hash = [...digest].map((byte) => byte.toString(16).padStart(2, '0')).join('');
    if (hash !== job.outputSHA256) {
      throw new Error("it doesn't match its SHA-256, so nothing was saved");
    }

    const link = document.createElement('a');
    link.href = URL.createObjectURL(result);
    link.download = `${name}${getTool(job.tool).extension ?? ''}`;
    link.click();
    setTimeout(() => URL.revokeObjectURL(link.href), SAVE_MS);
  } catch (problem) {
    error.textContent = `Can't download the result: ${getErrorMessage(problem)}`;
  }
  downloadingJob = undefined;
  renderPending();
}

/** @param {string} name */
function openJobDialog(name) {
  jobTarget = name;
  jobTargetName.textContent = name;
  find(jobDialog, '.error', HTMLElement).textContent = '';
  renderPending();
  jobDialog.showModal();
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

jobDialog.addEventListener('submit', (event) => {
  event.preventDefault();
  const name = jobTarget;
  const path = `${JOBS_PATH}/${name}`;
  void submit(
    path,
    (problem) => {
      const isShown = jobDialog.open && jobTarget === name;
      const item = jobsPage.list.querySelector(`[data-key="${name}"]`);
      if (isShown) find(jobDialog, '.error', HTMLElement).textContent = problem;
      if (item && (!isShown || !problem)) {
        find(item, '.error', HTMLElement).textContent = problem && `Can't delete: ${problem}`;
      }
    },
    async () => {
      await request('DELETE', path);
      jobs = jobs?.filter((job) => job.name !== name);
      render();
    }
  );
});

jobForm.root.addEventListener('change', renderJobForm);
jobForm.file.addEventListener('change', () => {
  const [file] = jobForm.file.files ?? [];
  jobForm.file.setCustomValidity(
    file && file.size > MAX_INPUT_BYTES ? 'Choose a file of at most 256 MiB.' : ''
  );
});
jobForm.root.addEventListener('submit', (event) => {
  event.preventDefault();
  if (submission || jobForm.root.reportValidity()) void submitJob();
});
jobForm.startOver.addEventListener('click', () => {
  submission = undefined;
  jobForm.error.textContent = '';
  render();
  jobForm.tool.focus();
});

for (const dialog of document.querySelectorAll('dialog')) {
  find(dialog, 'button[type="button"]', HTMLButtonElement).addEventListener('click', () =>
    dialog.close()
  );
}
for (const textarea of [launch.keys, newKeys]) {
  textarea.addEventListener('input', () => textarea.setCustomValidity(''));
}
deleteName.addEventListener('input', renderPending);
setup.root.addEventListener('input', renderSetup);
cli.root.addEventListener('input', renderCli);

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
  // NOTE: phones hide main on the list page, so an error that arrived there is still unread.
  if (find(document, 'main', HTMLElement).checkVisibility()) {
    if (!launch.root.hidden) launch.error.textContent = '';
    else if (!devicesPage.root.hidden) devicesPage.error.textContent = '';
    else if (!jobsPage.root.hidden) {
      if (!submission) jobForm.error.textContent = '';
    } else if (selected) problemById.delete(selected.id);
    else selectedId = undefined;
  }
  render();
  scrollTo(0, 0);
  if (!devicesPage.root.hidden) {
    devicesPage.heading.focus();
    void refresh();
  } else if (!jobsPage.root.hidden) {
    jobsPage.heading.focus();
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
