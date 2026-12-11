import { usePosture, useReservedRegions } from '@pandoks.com/react-native-reserved-regions';
import { useHinge } from 'expo-hinge';
import { useTheme } from 'expo-router';
import {
  Platform,
  StyleSheet,
  Text,
  useColorScheme,
  useWindowDimensions,
  View
} from 'react-native';
import { useSafeAreaInsets } from 'react-native-safe-area-context';

import { Screen } from '@/components/screen';

type RowProps = { label: string; value?: string | null; first?: boolean };

function DeviceRow({ label, value, first }: RowProps) {
  const { colors } = useTheme();
  return (
    <View style={[styles.row, first && styles.firstRow, { borderColor: colors.border }]}>
      <Text dynamicTypeRamp="body" style={[styles.label, { color: colors.text }]}>
        {label}
      </Text>
      <Text dynamicTypeRamp="body" style={[styles.value, { color: colors.text }]}>
        {value}
      </Text>
    </View>
  );
}

function ReservedRegionsRows() {
  const regions = useReservedRegions({ includeInactive: true });
  const posture = usePosture();
  const hinge = useHinge();

  return (
    <>
      <DeviceRow label="Posture" value={posture} />
      <DeviceRow
        label="Hinge"
        value={hinge ? `${Math.round(hinge.angle)}° ${hinge.status}` : 'None'}
      />
      {regions.map(({ kind, frame, active }, index) => (
        <DeviceRow
          key={`${kind}-${index}`}
          label={`${kind === 'division' ? 'Division' : 'Occlusion'}${active ? '' : ' (inactive)'}`}
          value={`${Math.round(frame.x)}, ${Math.round(frame.y)} ${Math.round(frame.width)} × ${Math.round(frame.height)}`}
        />
      ))}
    </>
  );
}

export default function DeviceScreen() {
  const colorScheme = useColorScheme();
  const { width, height, fontScale } = useWindowDimensions();
  const insets = useSafeAreaInsets();
  const { colors } = useTheme();

  const rows: [string, string | null | undefined][] = [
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
          <DeviceRow key={label} label={label} value={value} first={index === 0} />
        ))}
        <ReservedRegionsRows />
      </View>
    </Screen>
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
