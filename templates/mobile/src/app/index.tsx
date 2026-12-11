import { useReservedRegions } from '@pandoks.com/react-native-reserved-regions';
import { useTheme } from 'expo-router';
import { type ComponentRef, useCallback, useLayoutEffect, useRef, useState } from 'react';
import { StyleSheet, Text, useWindowDimensions, View } from 'react-native';
import { useSafeAreaInsets } from 'react-native-safe-area-context';

import { Screen } from '@/components/screen';

const cardTitles = ['Inbox', 'Today', 'Upcoming', 'Projects', 'Archive', 'Trash'];

// NOTE: Material window size class breakpoints (compact, medium, expanded)
function columnsFor(width: number) {
  return width >= 840 ? 3 : width >= 600 ? 2 : 1;
}

export default function HomeScreen() {
  const { width: windowWidth } = useWindowDimensions();
  // NOTE: an iPad sidebar narrows the pane beside it, not the window
  const [measuredPane, setMeasuredPane] = useState<{ windowWidth: number; width: number } | null>(
    null
  );
  const paneWidth = measuredPane?.windowWidth === windowWidth ? measuredPane.width : windowWidth;
  const { colors } = useTheme();
  const gridRef = useRef<ComponentRef<typeof View>>(null);
  const [grid, setGrid] = useState({ x: 0, width: 0 });
  const insets = useSafeAreaInsets();
  const fold = useReservedRegions({ includeInactive: true }).find(
    (region) => region.kind === 'division' && region.frame.height > region.frame.width
  );

  const measureGrid = useCallback(() => {
    gridRef.current?.measureInWindow((x, _y, width) =>
      setGrid((previous) =>
        previous.x === x && previous.width === width ? previous : { x, width }
      )
    );
  }, []);

  // NOTE: measuring before paint keeps cards off the fold from the first frame
  useLayoutEffect(() => {
    if (fold) measureGrid();
  }, [fold, insets.left, insets.right, measureGrid, paneWidth, windowWidth]);

  const foldStart = fold ? fold.frame.x - grid.x : 0;
  const foldEnd = fold ? foldStart + fold.frame.width : 0;
  const split = foldStart > 0 && foldEnd < grid.width;
  const panes = split
    ? [{ width: foldStart }, { flex: 1, marginLeft: foldEnd - foldStart }]
    : [{ flex: 1 }];
  const paneColumns = split
    ? columnsFor(Math.min(foldStart, grid.width - foldEnd))
    : columnsFor(paneWidth);
  const cardStyle = [styles.card, { backgroundColor: colors.card, borderColor: colors.border }];

  return (
    <View
      testID="pane"
      style={styles.root}
      onLayout={({ nativeEvent }) => {
        const width = nativeEvent.layout.width;
        setMeasuredPane((previous) =>
          previous?.windowWidth === windowWidth && previous.width === width
            ? previous
            : { windowWidth, width }
        );
      }}
    >
      <Screen title="Home">
        <View
          ref={gridRef}
          testID="grid"
          style={[styles.grid, split && styles.splitGrid]}
          onLayout={fold ? measureGrid : undefined}
        >
          {/* TODO: drop the pane count from the key once https://github.com/react/react-native/issues/59741
              is fixed; Fabric keeps a pane's old width when it changes from a fixed width to flex */}
          {panes.map((paneStyle, paneIndex) => (
            <View
              key={`${panes.length}-${paneIndex}`}
              testID="grid-pane"
              style={[styles.pane, paneStyle]}
            >
              {cardTitles
                .filter(
                  (_, index) =>
                    Math.floor((index % (paneColumns * panes.length)) / paneColumns) === paneIndex
                )
                .map((title) => (
                  <View
                    key={title}
                    testID="card"
                    style={[styles.cell, { width: `${100 / paneColumns}%` }]}
                  >
                    <View style={cardStyle}>
                      <Text style={[styles.cardTitle, { color: colors.text }]}>{title}</Text>
                    </View>
                  </View>
                ))}
            </View>
          ))}
        </View>
      </Screen>
    </View>
  );
}

const styles = StyleSheet.create({
  root: { flex: 1 },
  grid: { flexDirection: 'row', margin: -8 },
  splitGrid: { direction: 'ltr' },
  pane: { flexDirection: 'row', flexWrap: 'wrap' },
  cell: { padding: 8 },
  card: { minHeight: 96, padding: 16, borderRadius: 16, borderWidth: StyleSheet.hairlineWidth },
  cardTitle: { fontSize: 17, fontWeight: '600' }
});
