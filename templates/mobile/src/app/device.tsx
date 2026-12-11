import { useTheme } from 'expo-router';
import {
  Platform,
  Pressable,
  StyleSheet,
  Text,
  useColorScheme,
  useWindowDimensions,
  View
} from 'react-native';
import { useSafeAreaInsets } from 'react-native-safe-area-context';
import {
  scheduleNotification,
  useDevicePushToken,
  useNotificationPermission
} from '@pandoks.com/react-native-notifications';

import { Screen } from '@/components/screen';

export default function DeviceScreen() {
  const colorScheme = useColorScheme();
  const { width, height, fontScale } = useWindowDimensions();
  const insets = useSafeAreaInsets();
  const { colors } = useTheme();

  const rows = [
    ['Color scheme', colorScheme],
    ['Window', `${Math.round(width)} × ${Math.round(height)}`],
    ['Font scale', fontScale.toFixed(2)],
    ['Safe area', [insets.top, insets.right, insets.bottom, insets.left].map(Math.round).join(' ')],
    ['Platform', `${Platform.OS} ${Platform.Version}`]
  ];

  return (
    <Screen title="Device">
      <View style={[styles.list, { backgroundColor: colors.card, borderColor: colors.border }]}>
        {rows.map(([label, value], index) => (
          <View
            key={label}
            style={[styles.row, index === 0 && styles.firstRow, { borderColor: colors.border }]}
          >
            <Text style={[styles.label, { color: colors.text }]}>{label}</Text>
            <Text style={[styles.value, { color: colors.text }]}>{value}</Text>
          </View>
        ))}
      </View>
      <NotificationRows />
    </Screen>
  );
}

function NotificationRows() {
  const { colors } = useTheme();
  const [permission, requestPermission] = useNotificationPermission();
  const { token, error } = useDevicePushToken();

  const rows = [
    ['Notifications', permission?.status],
    ['Push token', token ?? (error?.message || 'pending')]
  ];
  const actions = [
    { label: 'Allow notifications', onPress: requestPermission },
    {
      label: 'Notify in 5 seconds',
      onPress: () =>
        scheduleNotification({
          title: 'Mobile Template',
          body: 'Tap to open the Device tab',
          url: '/device',
          trigger: { seconds: 5 }
        })
    }
  ];
  const listStyle = [styles.list, { backgroundColor: colors.card, borderColor: colors.border }];

  return (
    <>
      <View style={listStyle}>
        {rows.map(([label, value], index) => (
          <View
            key={label}
            style={[styles.row, index === 0 && styles.firstRow, { borderColor: colors.border }]}
          >
            <Text style={[styles.label, { color: colors.text }]} dynamicTypeRamp="body">
              {label}
            </Text>
            {/* TODO: Android clips selectable text instead of truncating it: https://github.com/facebook/react-native/issues/48921 */}
            <Text
              style={[styles.value, { color: colors.text }]}
              dynamicTypeRamp="body"
              numberOfLines={Platform.OS === 'ios' ? 1 : undefined}
              ellipsizeMode="middle"
              selectable
            >
              {value}
            </Text>
          </View>
        ))}
      </View>
      <View style={listStyle}>
        {actions.map(({ label, onPress }, index) => (
          <Pressable
            key={label}
            role="button"
            onPress={() => void onPress()}
            style={({ pressed }) => [
              styles.row,
              index === 0 && styles.firstRow,
              { borderColor: colors.border, opacity: pressed ? 0.5 : 1 }
            ]}
          >
            <Text style={[styles.label, { color: colors.primary }]} dynamicTypeRamp="body">
              {label}
            </Text>
          </Pressable>
        ))}
      </View>
    </>
  );
}

const styles = StyleSheet.create({
  list: { borderRadius: 16, borderWidth: StyleSheet.hairlineWidth, overflow: 'hidden' },
  row: {
    flexDirection: 'row',
    flexWrap: 'wrap',
    justifyContent: 'space-between',
    gap: 16,
    padding: 16,
    borderTopWidth: StyleSheet.hairlineWidth
  },
  firstRow: { borderTopWidth: 0 },
  label: { fontSize: 17 },
  value: { fontSize: 17, opacity: 0.6, fontVariant: ['tabular-nums'] }
});
