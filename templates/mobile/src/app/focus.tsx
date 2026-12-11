import {
  getProgressActivities,
  startProgressActivity,
  type ProgressActivity,
  type ProgressActivityState
} from '@pandoks.com/react-native-live-updates';
import { useTheme } from 'expo-router';
import { useCallback, useEffect, useRef, useState, type RefObject } from 'react';
import { PermissionsAndroid, Platform, Pressable, StyleSheet, Text, View } from 'react-native';

import { Screen } from '@/components/screen';
import FocusWidget from '@/widgets/focus-widget';

const SESSION_MS = 30_000;
const EXTEND_MS = 10_000;

type Session = { activity: ProgressActivity; state: ProgressActivityState };

function formatTime(epochMs: number) {
  return new Date(epochMs).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' });
}

function enqueue(queue: RefObject<Promise<void>>, operation: () => Promise<void>) {
  queue.current = queue.current.then(operation, operation).catch(() => {});
}

function showFocusing(endsAt: number) {
  const focusing = { title: 'Focusing', caption: `Until ${formatTime(endsAt)}` };
  const done = { title: 'Done', caption: `At ${formatTime(endsAt)}` };
  if (Platform.OS === 'android') {
    FocusWidget.updateSnapshot({ ...focusing, next: { date: endsAt, ...done } });
    return;
  }
  FocusWidget.updateTimeline([
    { date: new Date(), props: focusing },
    { date: new Date(endsAt), props: done }
  ]);
}

export default function FocusScreen() {
  const { colors } = useTheme();
  const [session, setSession] = useState<Session | null>(null);
  const [now, setNow] = useState(Date.now);
  const [token, setToken] = useState<{ activity: ProgressActivity; value: string } | null>(null);
  // NOTE: Start waits while leftover recovery or a start call is in flight
  const [busy, setBusy] = useState(true);
  const [startError, setStartError] = useState<string | null>(null);
  const sessionRef = useRef<Session | null>(null);
  const nativeQueue = useRef(Promise.resolve());
  const activeActivity = session?.activity ?? null;
  const pushToken = token?.activity === activeActivity ? token.value : null;

  const finish = useCallback(
    (title: string, endedAt: number, finalState?: ProgressActivityState) => {
      const current = sessionRef.current;
      if (!current) return;
      sessionRef.current = null;
      setSession(null);
      FocusWidget.updateSnapshot({ title, caption: `At ${formatTime(endedAt)}` });
      enqueue(nativeQueue, () => current.activity.end(finalState));
    },
    []
  );

  useEffect(() => {
    let mounted = true;
    void getProgressActivities()
      .then(async (activities) => {
        if (activities.length === 0) return;
        // NOTE: iOS can't read a recovered activity's endsAt, so check the widget timeline's Done entry
        const endTimes = (
          Platform.OS === 'android'
            ? activities.map((activity) => activity.endsAt ?? 0)
            : (await FocusWidget.getTimeline()).map((entry) => entry.date.getTime())
        ).filter((time) => Number.isFinite(time) && time > 0);
        const currentTime = Date.now();
        const endsAt = endTimes.length > 0 ? Math.max(...endTimes) : Number.POSITIVE_INFINITY;
        FocusWidget.updateSnapshot(
          endsAt > currentTime
            ? { title: 'Stopped', caption: `At ${formatTime(currentTime)}` }
            : { title: 'Done', caption: `At ${formatTime(endsAt)}` }
        );
        await Promise.all(activities.map((activity) => activity.end()));
      })
      .catch(() => {})
      .finally(() => {
        if (mounted) setBusy(false);
      });
    return () => {
      mounted = false;
    };
  }, []);

  useEffect(() => {
    if (!activeActivity) return;
    let current = true;
    const subscription = activeActivity.addPushTokenListener((value) => {
      if (current) setToken({ activity: activeActivity, value });
    });
    void activeActivity.getPushToken().then(
      (value) => {
        if (current && value) setToken({ activity: activeActivity, value });
      },
      () => {}
    );
    return () => {
      current = false;
      subscription.remove();
    };
  }, [activeActivity]);

  useEffect(() => {
    if (!session) return;
    const tick = setInterval(() => setNow(Date.now()), 1000);
    const timeout = setTimeout(
      () => finish('Done', session.state.endsAt, session.state),
      Math.max(0, session.state.endsAt - Date.now())
    );
    return () => {
      clearInterval(tick);
      clearTimeout(timeout);
    };
  }, [session, finish]);

  async function start() {
    if (busy) return;
    setBusy(true);
    try {
      if (Platform.OS === 'android' && Number(Platform.Version) >= 33) {
        await PermissionsAndroid.request(PermissionsAndroid.PERMISSIONS.POST_NOTIFICATIONS);
      }
      const startedAt = Date.now();
      const state = {
        title: 'Focus',
        text: 'Stay on task',
        startedAt,
        endsAt: startedAt + SESSION_MS
      };
      const activity = await startProgressActivity(state);
      const nextSession = { activity, state };
      sessionRef.current = nextSession;
      setNow(startedAt);
      setSession(nextSession);
      showFocusing(state.endsAt);
      setStartError(null);
    } catch (error) {
      setStartError(error instanceof Error ? error.message : String(error));
    } finally {
      setBusy(false);
    }
  }

  function extend() {
    const current = sessionRef.current;
    if (!current) return;
    const state = {
      ...current.state,
      text: 'Ten more seconds',
      endsAt: current.state.endsAt + EXTEND_MS
    };
    const nextSession = { ...current, state };
    sessionRef.current = nextSession;
    setSession(nextSession);
    showFocusing(state.endsAt);
    enqueue(nativeQueue, () => nextSession.activity.update(state));
  }

  const remaining = Math.ceil(
    (session ? Math.max(0, session.state.endsAt - now) : SESSION_MS) / 1000
  );

  return (
    <Screen title="Focus">
      <View style={[styles.card, { backgroundColor: colors.card, borderColor: colors.border }]}>
        <Text testID="focus-timer" style={[styles.timer, { color: colors.text }]}>
          {`${Math.floor(remaining / 60)}:${String(remaining % 60).padStart(2, '0')}`}
        </Text>
        <Text testID="focus-caption" style={[styles.caption, { color: colors.text }]}>
          {session?.state.text ??
            startError ??
            'Follow it from the Lock Screen and the Focus widget.'}
        </Text>
        <View style={styles.actions}>
          {session ? (
            <>
              <Pressable
                testID="focus-extend"
                accessibilityRole="button"
                style={[styles.button, { backgroundColor: colors.border }]}
                onPress={extend}
              >
                <Text style={[styles.buttonLabel, { color: colors.text }]}>+10 s</Text>
              </Pressable>
              <Pressable
                testID="focus-stop"
                accessibilityRole="button"
                style={[styles.button, { backgroundColor: colors.border }]}
                onPress={() => finish('Stopped', Date.now())}
              >
                <Text style={[styles.buttonLabel, { color: colors.text }]}>Stop</Text>
              </Pressable>
            </>
          ) : (
            <Pressable
              testID="focus-start"
              accessibilityRole="button"
              disabled={busy}
              style={[styles.button, { backgroundColor: colors.primary }]}
              onPress={() => void start()}
            >
              <Text style={[styles.buttonLabel, { color: 'white' }]}>Start</Text>
            </Pressable>
          )}
        </View>
        {pushToken && (
          <Text
            testID="focus-push-token"
            numberOfLines={1}
            style={[styles.caption, { color: colors.text }]}
          >
            {`Push token ${pushToken}`}
          </Text>
        )}
      </View>
    </Screen>
  );
}

const styles = StyleSheet.create({
  card: { padding: 16, gap: 12, borderRadius: 16, borderWidth: StyleSheet.hairlineWidth },
  timer: { fontSize: 64, fontWeight: '200', fontVariant: ['tabular-nums'] },
  caption: { fontSize: 15, opacity: 0.6 },
  actions: { flexDirection: 'row', gap: 12 },
  button: { flex: 1, alignItems: 'center', padding: 14, borderRadius: 12 },
  buttonLabel: { fontSize: 17, fontWeight: '600' }
});
