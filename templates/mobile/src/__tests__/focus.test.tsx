import {
  getProgressActivities,
  startProgressActivity,
  type ProgressActivity
} from '@pandoks.com/react-native-live-updates';
import { act, userEvent } from '@testing-library/react-native';
import { renderRouter, screen } from 'expo-router/testing-library';
import { PermissionsAndroid, Platform } from 'react-native';

import FocusScreen from '@/app/focus';
import FocusWidget from '@/widgets/focus-widget';

jest.mock('@pandoks.com/react-native-live-updates', () => ({
  getProgressActivities: jest.fn(() => Promise.resolve([])),
  startProgressActivity: jest.fn()
}));
jest.mock('@/widgets/focus-widget', () => ({
  updateSnapshot: jest.fn(),
  updateTimeline: jest.fn(),
  getTimeline: jest.fn(() => Promise.resolve([]))
}));

const activity: ProgressActivity = {
  update: async () => {},
  end: async () => {},
  getPushToken: () => Promise.resolve('activity-token'),
  addPushTokenListener: () => ({ remove() {} })
};

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((resolvePromise) => {
    resolve = resolvePromise;
  });
  return { promise, resolve };
}

function formatTime(epochMs: number) {
  return new Date(epochMs).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' });
}

async function renderFocus(fakeTimers = false) {
  const user = userEvent.setup(fakeTimers ? { advanceTimers: jest.advanceTimersByTime } : {});
  await renderRouter({ index: FocusScreen });
  return user;
}

beforeEach(() => {
  jest.clearAllMocks();
  jest.restoreAllMocks();
});

afterEach(() => {
  jest.useRealTimers();
});

test('starts one activity per Start tap and shows errors', async () => {
  let fail!: (error: Error) => void;
  jest.mocked(startProgressActivity).mockReturnValueOnce(
    new Promise((_resolve, reject) => {
      fail = reject;
    })
  );
  const user = await renderFocus();

  await user.press(screen.getByTestId('focus-start'));
  await user.press(screen.getByTestId('focus-start'));
  expect(startProgressActivity).toHaveBeenCalledTimes(1);

  await act(async () => {
    fail(new Error('Notifications are disabled'));
    await Promise.resolve();
  });
  expect(screen.getByTestId('focus-caption')).toHaveTextContent('Notifications are disabled');
});

test('manages push tokens across stop, restart, and stale resolves', async () => {
  const remove = jest.fn();
  const staleToken = deferred<string | null>();
  jest
    .mocked(startProgressActivity)
    .mockResolvedValueOnce({ ...activity, addPushTokenListener: () => ({ remove }) })
    .mockResolvedValueOnce({ ...activity, getPushToken: () => staleToken.promise })
    .mockResolvedValueOnce({ ...activity, getPushToken: () => Promise.resolve(null) });
  const user = await renderFocus();

  await user.press(screen.getByTestId('focus-start'));
  expect(screen.getByTestId('focus-push-token')).toHaveTextContent('Push token activity-token');
  await user.press(screen.getByTestId('focus-stop'));
  expect(screen.queryByTestId('focus-push-token')).toBeNull();
  expect(remove).toHaveBeenCalledTimes(1);

  await user.press(screen.getByTestId('focus-start'));
  await user.press(screen.getByTestId('focus-stop'));
  await user.press(screen.getByTestId('focus-start'));
  await act(() => {
    staleToken.resolve('stale-token');
  });
  expect(screen.queryByTestId('focus-push-token')).toBeNull();
});

test('ends a finished session with its final state so iOS keeps showing Done', async () => {
  jest.useFakeTimers();
  const finished = { ...activity, end: jest.fn(async () => {}) };
  jest.mocked(startProgressActivity).mockResolvedValueOnce(finished);
  const user = await renderFocus(true);

  await user.press(screen.getByTestId('focus-start'));
  await act(() => jest.advanceTimersByTimeAsync(30_000));

  expect(finished.end).toHaveBeenCalledWith(expect.objectContaining({ title: 'Focus' }));
});

test('waits to start until leftover recovery finishes, then allows starting', async () => {
  const timeline = deferred<{ date: Date; props: { title: string; caption: string } }[]>();
  const leftover = { ...activity, end: jest.fn(async () => {}) };
  jest.mocked(getProgressActivities).mockResolvedValueOnce([leftover]);
  jest.mocked(FocusWidget).getTimeline.mockReturnValueOnce(timeline.promise);
  jest.mocked(startProgressActivity).mockResolvedValueOnce(activity);
  const user = await renderFocus();

  await user.press(screen.getByTestId('focus-start'));
  expect(startProgressActivity).not.toHaveBeenCalled();

  await act(async () => {
    timeline.resolve([]);
    await Promise.resolve();
  });
  expect(leftover.end).toHaveBeenCalledTimes(1);

  await user.press(screen.getByTestId('focus-start'));
  expect(startProgressActivity).toHaveBeenCalledTimes(1);
});

test.each([
  ['iOS unfinished leftover', 'ios', 10_000, 'Stopped'],
  ['iOS finished leftover', 'ios', -10_000, 'Done'],
  ['iOS empty-timeline leftover', 'ios', null, 'Stopped'],
  ['Android finished leftover', 'android', -10_000, 'Done'],
  ['Android unfinished leftover', 'android', 10_000, 'Stopped']
] as const)('recovers %s with exact widget state', async (_label, os, deltaMs, expectedTitle) => {
  jest.useFakeTimers().setSystemTime(new Date('2026-06-15T14:30:00Z'));
  jest.replaceProperty(Platform, 'OS', os);
  const now = Date.now();
  const endsAt = deltaMs != null ? now + deltaMs : undefined;
  const leftover = {
    ...activity,
    endsAt: os === 'android' ? endsAt : undefined,
    end: jest.fn(async () => {})
  };
  jest.mocked(getProgressActivities).mockResolvedValueOnce([leftover]);
  if (os === 'ios') {
    jest
      .mocked(FocusWidget)
      .getTimeline.mockResolvedValueOnce(
        endsAt == null
          ? []
          : [{ date: new Date(endsAt), props: { title: 'Done', caption: 'At 2:30 PM' } }]
      );
  }

  await renderFocus(true);

  const expectedTime = expectedTitle === 'Done' ? endsAt! : now;
  expect(leftover.end).toHaveBeenCalledTimes(1);
  expect(jest.mocked(FocusWidget).updateSnapshot.mock.calls).toContainEqual([
    { title: expectedTitle, caption: `At ${formatTime(expectedTime)}` }
  ]);
});

test('serializes rapid +10 s taps without dropping increments', async () => {
  jest.useFakeTimers().setSystemTime(new Date('2026-06-15T14:30:00Z'));
  const firstUpdate = deferred<void>();
  const update = jest
    .fn()
    .mockReturnValueOnce(firstUpdate.promise)
    .mockResolvedValueOnce(undefined);
  const end = jest.fn(async () => {});
  jest.mocked(startProgressActivity).mockResolvedValueOnce({ ...activity, update, end });
  const user = await renderFocus(true);

  await user.press(screen.getByTestId('focus-start'));
  const { startedAt } = jest.mocked(startProgressActivity).mock.calls[0][0];
  await user.press(screen.getByTestId('focus-extend'));
  await user.press(screen.getByTestId('focus-extend'));

  expect(update).toHaveBeenCalledTimes(1);
  expect(update).toHaveBeenNthCalledWith(
    1,
    expect.objectContaining({ text: 'Ten more seconds', endsAt: startedAt + 40_000 })
  );

  await act(async () => {
    firstUpdate.resolve(undefined);
    await Promise.resolve();
  });

  expect(update).toHaveBeenCalledTimes(2);
  expect(update).toHaveBeenNthCalledWith(
    2,
    expect.objectContaining({ text: 'Ten more seconds', endsAt: startedAt + 50_000 })
  );
  expect(screen.getByTestId('focus-caption')).toHaveTextContent('Ten more seconds');

  await act(() => jest.advanceTimersByTimeAsync(30_000));
  expect(end).not.toHaveBeenCalled();
  expect(screen.getByTestId('focus-stop')).toBeTruthy();

  await act(() => jest.advanceTimersByTimeAsync(20_000));
  expect(end).toHaveBeenCalledWith(
    expect.objectContaining({
      title: 'Focus',
      text: 'Ten more seconds',
      endsAt: startedAt + 50_000
    })
  );
});

test('requests Android 13+ notification permission before starting and skips below API 33', async () => {
  jest.useFakeTimers();
  jest.replaceProperty(Platform, 'OS', 'android');
  const versionSpy = jest.spyOn(Platform, 'Version', 'get').mockReturnValue(33);
  const permission =
    deferred<(typeof PermissionsAndroid.RESULTS)[keyof typeof PermissionsAndroid.RESULTS]>();
  const requestSpy = jest
    .spyOn(PermissionsAndroid, 'request')
    .mockReturnValueOnce(permission.promise);
  jest
    .mocked(startProgressActivity)
    .mockResolvedValueOnce(activity)
    .mockResolvedValueOnce(activity);
  const user = await renderFocus(true);

  await user.press(screen.getByTestId('focus-start'));
  await act(() => jest.advanceTimersByTimeAsync(20_000));
  const grantedAt = Date.now();
  permission.resolve(PermissionsAndroid.RESULTS.GRANTED);
  await act(() => jest.advanceTimersByTimeAsync(0));

  expect(startProgressActivity).toHaveBeenCalledWith(
    expect.objectContaining({ startedAt: grantedAt, endsAt: grantedAt + 30_000 })
  );

  await user.press(screen.getByTestId('focus-stop'));
  requestSpy.mockClear();
  versionSpy.mockReturnValue(32);
  await user.press(screen.getByTestId('focus-start'));
  expect(requestSpy).not.toHaveBeenCalled();
});

test('swallows ERR_LIVE_ACTIVITY_NOT_FOUND on iOS without hiding other errors', async () => {
  const notFound = Object.assign(new Error("Can't find live activity with id: 1"), {
    code: 'ERR_LIVE_ACTIVITY_NOT_FOUND'
  });
  const nativeActivity = {
    update: jest
      .fn<Promise<void>, []>()
      .mockRejectedValueOnce(notFound)
      .mockRejectedValueOnce(new Error('boom')),
    end: jest.fn<Promise<void>, []>().mockRejectedValueOnce(notFound),
    getPushToken: jest.fn<Promise<string | null>, []>().mockRejectedValueOnce(notFound),
    addPushTokenListener: jest.fn(() => ({ remove() {} }))
  };

  let realStart!: typeof startProgressActivity;
  jest.isolateModules(() => {
    jest.doMock('expo-widgets', () => ({
      createLiveActivity: () => ({ start: () => nativeActivity, getInstances: () => [] })
    }));
    jest.doMock('@expo/ui/swift-ui', () => ({}));
    jest.doMock('@expo/ui/swift-ui/modifiers', () => ({}));
    realStart = jest.requireActual<{ startProgressActivity: typeof startProgressActivity }>(
      '@pandoks.com/react-native-live-updates'
    ).startProgressActivity;
  });

  const state = { title: 'Focus', text: 'Stay on task', startedAt: 1000, endsAt: 31_000 };
  const handle = await realStart(state);

  await expect(handle.update(state)).resolves.toBeUndefined();
  await expect(handle.end()).resolves.toBeUndefined();
  await expect(handle.getPushToken()).resolves.toBeNull();
  await expect(handle.update(state)).rejects.toThrow('boom');
});
