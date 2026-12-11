import {
  type ReservedRegion,
  ReservedRegionsProvider,
  usePosture,
  useReservedRegions
} from '@pandoks.com/react-native-reserved-regions';
import { act, fireEvent, render, screen } from '@testing-library/react-native';
import type * as Expo from 'expo';
import { type ComponentProps, memo } from 'react';
import type * as ReactNative from 'react-native';
import { Dimensions, Text, View } from 'react-native';

let mockRegions: ReservedRegion[] = [];

jest.mock('expo', () => {
  const { View: MockView } = jest.requireActual<typeof ReactNative>('react-native');
  return {
    ...jest.requireActual<typeof Expo>('expo'),
    requireNativeModule: () => ({ getRegions: () => mockRegions }),
    requireNativeView: () => (props: ComponentProps<typeof MockView>) => (
      <MockView testID="reserved-regions-view" {...props} />
    )
  };
});

const verticalFold: ReservedRegion = {
  kind: 'division',
  frame: { x: 414, y: 0, width: 24, height: 883 },
  active: true
};
const horizontalFold: ReservedRegion = {
  kind: 'division',
  frame: { x: 0, y: 420, width: 852, height: 24 },
  active: true
};
const inactiveFold: ReservedRegion = { ...verticalFold, active: false };
const cameraOcclusion: ReservedRegion = {
  kind: 'occlusion',
  frame: { x: 180, y: 0, width: 40, height: 28 },
  active: true
};

beforeEach(() => {
  mockRegions = [];
  jest.restoreAllMocks();
  Dimensions.set({ window: { width: 400, height: 800, scale: 2, fontScale: 1 } });
});

test('throws when useReservedRegions is called outside ReservedRegionsProvider', async () => {
  const errorSpy = jest.spyOn(console, 'error').mockImplementation(() => {});
  function Consumer() {
    useReservedRegions();
    return null;
  }

  try {
    await expect(render(<Consumer />)).rejects.toThrow(
      'useReservedRegions must be used inside ReservedRegionsProvider'
    );
  } finally {
    errorSpy.mockRestore();
  }
});

test('filters inactive regions by default and exposes them with includeInactive', async () => {
  mockRegions = [verticalFold, inactiveFold, cameraOcclusion];
  function Consumer() {
    const active = useReservedRegions();
    const all = useReservedRegions({ includeInactive: true });
    return <Text testID="counts">{`${active.length}/${all.length}`}</Text>;
  }

  await render(
    <ReservedRegionsProvider>
      <Consumer />
    </ReservedRegionsProvider>
  );

  expect(screen.getByTestId('counts')).toHaveTextContent('2/3');
});

test.each([
  [[verticalFold], 'book'],
  [[horizontalFold], 'tabletop'],
  [[inactiveFold, cameraOcclusion], 'flat']
])('derives posture %# from the active fold orientation', async (regions, expected) => {
  mockRegions = regions;
  function Consumer() {
    return <Text testID="posture">{usePosture()}</Text>;
  }

  await render(
    <ReservedRegionsProvider>
      <Consumer />
    </ReservedRegionsProvider>
  );

  expect(screen.getByTestId('posture')).toHaveTextContent(expected);
});

test('updates synchronously on window resize and on native regionsChange events', async () => {
  function Consumer() {
    return <Text testID="posture">{usePosture()}</Text>;
  }

  await render(
    <ReservedRegionsProvider>
      <Consumer />
    </ReservedRegionsProvider>
  );
  expect(screen.getByTestId('posture')).toHaveTextContent('flat');

  mockRegions = [verticalFold];
  await act(() => {
    Dimensions.set({ window: { width: 852, height: 883, scale: 2, fontScale: 1 } });
  });
  expect(screen.getByTestId('posture')).toHaveTextContent('book');

  await fireEvent(screen.getByTestId('reserved-regions-view'), 'regionsChange', {
    nativeEvent: { regions: [horizontalFold] }
  });
  expect(screen.getByTestId('posture')).toHaveTextContent('tabletop');
});

test('skips consumer re-renders when native events or resizes report identical regions', async () => {
  mockRegions = [verticalFold];
  let renderCount = 0;

  const Consumer = memo(function Consumer() {
    renderCount += 1;
    const regions = useReservedRegions();
    return <View testID="consumer" accessibilityLabel={String(regions.length)} />;
  });

  await render(
    <ReservedRegionsProvider>
      <Consumer />
    </ReservedRegionsProvider>
  );
  expect(renderCount).toBe(1);

  await fireEvent(screen.getByTestId('reserved-regions-view'), 'regionsChange', {
    nativeEvent: { regions: [{ ...verticalFold, frame: { ...verticalFold.frame } }] }
  });
  expect(renderCount).toBe(1);

  mockRegions = [{ ...verticalFold, frame: { ...verticalFold.frame } }];
  await act(() => {
    Dimensions.set({ window: { width: 852, height: 883, scale: 2, fontScale: 1 } });
  });
  expect(renderCount).toBe(1);

  await fireEvent(screen.getByTestId('reserved-regions-view'), 'regionsChange', {
    nativeEvent: { regions: [{ ...verticalFold, frame: { ...verticalFold.frame, x: 400 } }] }
  });
  expect(renderCount).toBe(2);
});
