# @pandoks.com/react-native-live-updates

One progress-activity API for iOS Live Activities (`expo-widgets`, Lock Screen and Dynamic Island)
and Android Live Updates (promoted `ProgressStyle` on Android 16+, ongoing progress notification on
Android 8–15, dismissible notification on Android 7 / API 24–25).

- **Lifecycle:** iOS fills its bar while suspended, shows Done at `endsAt` (simulator: >= 2 min),
  keeps `end(finalState)` until system dismissal, and ends after 8 h. Android updates on `update`,
  times out at `endsAt` on Android 8+, and reloads widgets on dismissal/timeout (via an inexact
  alarm on Android 7 or early dismissal; reboot clears the notification and the alarm).
- **Permissions & recovery:** add the `expo-widgets` config plugin in `app.json`
  (`enablePushNotifications: true` for iOS tokens). `startProgressActivity` rejects if Live
  Activities, notifications, or the channel are disabled. Request `POST_NOTIFICATIONS` on Android
  13+ before picking `startedAt`. `getProgressActivities()` returns surviving activities (`endsAt`
  on Android).

```ts
if (Platform.OS === 'android' && Number(Platform.Version) >= 33) {
  await PermissionsAndroid.request(PermissionsAndroid.PERMISSIONS.POST_NOTIFICATIONS);
}
const startedAt = Date.now();
const activity = await startProgressActivity({
  title: 'Focus',
  text: 'Stay on task',
  startedAt,
  endsAt: startedAt + 30_000
});
const subscription = activity.addPushTokenListener((token) => {}); // iOS only; subscribe first
const pushToken = await activity.getPushToken(); // iOS only, null until issued
await activity.update({
  title: 'Focus',
  text: 'Ten more seconds',
  startedAt,
  endsAt: startedAt + 40_000
});
await activity.end(); // or end(finalState) once finished
subscription.remove();
```

iOS pushes use `apns-push-type: liveactivity` and topic `<bundle id>.push-type.liveactivity`
(`timestamp`/`stale-date` in s, `props` times in ms):

```json
{
  "aps": {
    "timestamp": 1767225610,
    "event": "update",
    "stale-date": 1767225640,
    "content-state": {
      "name": "ProgressActivity",
      "props": "{\"title\":\"Focus\",\"text\":\"Ten more seconds\",\"startedAt\":1767225600000,\"endsAt\":1767225640000}"
    }
  }
}
```
