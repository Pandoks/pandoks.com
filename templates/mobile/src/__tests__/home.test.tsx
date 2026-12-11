import {
  type ReservedRegion,
  ReservedRegionsProvider
} from '@pandoks.com/react-native-reserved-regions';
import type * as Expo from 'expo';
import { Slot } from 'expo-router';
import { act, fireEvent, renderRouter, screen, within } from 'expo-router/testing-library';
import { type ComponentProps, type ComponentRef } from 'react';
import type * as ReactNative from 'react-native';
import { Dimensions, type StyleProp, StyleSheet, View, type ViewStyle } from 'react-native';

import HomeScreen from '@/app/index';

let mockRegions: ReservedRegion[] = [];

jest.mock('expo', () => {
  const { View: MockView } = jest.requireActual<typeof ReactNative>('react-native');
  return {
    ...jest.requireActual<typeof Expo>('expo'),
    requireNativeModule: () => ({ getRegions: () => mockRegions }),
    requireNativeView: () => (props: ComponentProps<typeof MockView>) => <MockView {...props} />
  };
});

// NOTE: the jest preset mocks View as a class whose instances share these methods
const viewPrototype = (View as unknown as { prototype: ComponentRef<typeof View> }).prototype;

function renderHome() {
  return renderRouter({
    _layout: () => (
      <ReservedRegionsProvider>
        <Slot />
      </ReservedRegionsProvider>
    ),
    index: HomeScreen
  });
}

function renderedColumns() {
  const { width: cardWidth } = StyleSheet.flatten(
    screen.getAllByTestId('card')[0].props.style as StyleProp<ViewStyle>
  )!;
  return 100 / Number.parseFloat(String(cardWidth));
}

beforeEach(() => {
  mockRegions = [];
  jest.restoreAllMocks();
});

test.each([
  [599, 1],
  [600, 2],
  [839, 2],
  [840, 3]
])('lays out a %dpt wide window in %d columns', async (width, columns) => {
  Dimensions.set({ window: { width, height: 800, scale: 2, fontScale: 1 } });

  await renderHome();

  expect(renderedColumns()).toBeCloseTo(columns);
});

test('lays out the pane beside an iPad sidebar by its own width', async () => {
  Dimensions.set({ window: { width: 1133, height: 744, scale: 2, fontScale: 1 } });

  await renderHome();
  await fireEvent(screen.getByTestId('pane'), 'layout', {
    nativeEvent: { layout: { x: 0, y: 0, width: 810, height: 744 } }
  });

  expect(renderedColumns()).toBeCloseTo(2);
});

test('updates columns immediately when the window shrinks or grows after pane layout', async () => {
  Dimensions.set({ window: { width: 1133, height: 744, scale: 2, fontScale: 1 } });

  await renderHome();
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

test('splits the columns at a vertical fold and ignores horizontal folds and occlusions', async () => {
  Dimensions.set({ window: { width: 852, height: 883, scale: 2, fontScale: 1 } });
  mockRegions = [
    { kind: 'occlusion', frame: { x: 200, y: 0, width: 40, height: 883 }, active: true },
    { kind: 'division', frame: { x: 0, y: 400, width: 852, height: 24 }, active: true },
    { kind: 'division', frame: { x: 414, y: 0, width: 24, height: 883 }, active: false }
  ];
  jest
    .spyOn(viewPrototype, 'measureInWindow')
    .mockImplementation((callback) => callback(8, 100, 836, 400));

  await renderHome();

  expect(screen.getByTestId('grid')).toHaveStyle({ direction: 'ltr' });
  const [leftPane, rightPane] = screen.getAllByTestId('grid-pane');
  expect(leftPane).toHaveStyle({ width: 406 });
  expect(rightPane).toHaveStyle({ marginLeft: 24 });
  expect(screen.getAllByTestId('card')[0]).toHaveStyle({ width: '100%' });
  for (const cardTitle of ['Inbox', 'Upcoming', 'Archive']) {
    expect(within(leftPane).getByText(cardTitle)).toBeOnTheScreen();
  }
  for (const cardTitle of ['Today', 'Projects', 'Trash']) {
    expect(within(rightPane).getByText(cardTitle)).toBeOnTheScreen();
  }
});

test('measures the grid again when safe area insets move it', async () => {
  Dimensions.set({ window: { width: 852, height: 883, scale: 2, fontScale: 1 } });
  mockRegions = [
    { kind: 'division', frame: { x: 414, y: 0, width: 24, height: 883 }, active: false }
  ];
  let gridX = 8;
  jest
    .spyOn(viewPrototype, 'measureInWindow')
    .mockImplementation((callback) => callback(gridX, 100, 844 - gridX, 400));

  await renderHome();
  gridX = 38;
  await fireEvent(screen.root!, 'insetsChange', {
    nativeEvent: {
      insets: { top: 0, right: 0, bottom: 0, left: 30 },
      frame: { x: 0, y: 0, width: 852, height: 883 }
    }
  });

  expect(screen.getAllByTestId('grid-pane')[0]).toHaveStyle({ width: 376 });
});
