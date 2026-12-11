import { Dimensions, type StyleProp, StyleSheet, type ViewStyle } from 'react-native';
import { act, fireEvent, renderRouter, screen } from 'expo-router/testing-library';

import HomeScreen from '@/app/index';

function renderedColumns() {
  const { width: cardWidth } = StyleSheet.flatten(
    screen.getAllByTestId('card')[0].props.style as StyleProp<ViewStyle>
  )!;
  return 100 / Number.parseFloat(String(cardWidth));
}

test.each([
  [599, 1],
  [600, 2],
  [839, 2],
  [840, 3]
])('lays out a %dpt wide window in %d columns', async (width, columns) => {
  Dimensions.set({ window: { width, height: 800, scale: 2, fontScale: 1 } });

  await renderRouter({ index: HomeScreen });

  expect(renderedColumns()).toBeCloseTo(columns);
});

test('lays out the pane beside an iPad sidebar by its own width', async () => {
  Dimensions.set({ window: { width: 1133, height: 744, scale: 2, fontScale: 1 } });

  await renderRouter({ index: HomeScreen });
  await fireEvent(screen.getByTestId('pane'), 'layout', {
    nativeEvent: { layout: { x: 0, y: 0, width: 810, height: 744 } }
  });

  expect(renderedColumns()).toBeCloseTo(2);
});

test('updates columns immediately when the window shrinks or grows after pane layout', async () => {
  Dimensions.set({ window: { width: 1133, height: 744, scale: 2, fontScale: 1 } });

  await renderRouter({ index: HomeScreen });
  await fireEvent(screen.getByTestId('pane'), 'layout', {
    nativeEvent: { layout: { x: 0, y: 0, width: 810, height: 744 } }
  });
  expect(renderedColumns()).toBeCloseTo(2);

  await act(() => {
    Dimensions.set({ window: { width: 500, height: 744, scale: 2, fontScale: 1 } });
  });
  expect(renderedColumns()).toBeCloseTo(1);

  await fireEvent(screen.getByTestId('pane'), 'layout', {
    nativeEvent: { layout: { x: 0, y: 0, width: 500, height: 744 } }
  });
  await act(() => {
    Dimensions.set({ window: { width: 951, height: 669, scale: 2, fontScale: 1 } });
  });
  expect(renderedColumns()).toBeCloseTo(3);
});
