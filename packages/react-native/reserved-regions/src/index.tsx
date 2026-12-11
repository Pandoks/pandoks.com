import { requireNativeModule, requireNativeView } from 'expo';
import { createContext, use, useMemo, useState } from 'react';
import { type NativeSyntheticEvent, useWindowDimensions, type ViewProps } from 'react-native';

export type Rect = { x: number; y: number; width: number; height: number };
export type ReservedRegion = { kind: 'division' | 'occlusion'; frame: Rect; active: boolean };
export type Posture = 'flat' | 'book' | 'tabletop';

const ReservedRegions = requireNativeModule<{ getRegions(): ReservedRegion[] }>('ReservedRegions');
const ReservedRegionsView = requireNativeView<
  ViewProps & {
    onRegionsChange: (event: NativeSyntheticEvent<{ regions: ReservedRegion[] }>) => void;
  }
>('ReservedRegions');

const ReservedRegionsContext = createContext<{
  all: ReservedRegion[];
  active: ReservedRegion[];
} | null>(null);

function regionsEqual(left: ReservedRegion[], right: ReservedRegion[]) {
  return (
    left.length === right.length &&
    left.every(
      (region, index) =>
        region.kind === right[index].kind &&
        region.active === right[index].active &&
        region.frame.x === right[index].frame.x &&
        region.frame.y === right[index].frame.y &&
        region.frame.width === right[index].frame.width &&
        region.frame.height === right[index].frame.height
    )
  );
}

/** Shares the window's reserved regions, in window coordinates, with its descendants. */
export function ReservedRegionsProvider(props: ViewProps) {
  const { width, height } = useWindowDimensions();
  const [snapshot, setSnapshot] = useState(() => ({
    width,
    height,
    regions: ReservedRegions.getRegions()
  }));

  // NOTE: the view's event lands frames after a resize, so read the new regions in the same render
  if (snapshot.width !== width || snapshot.height !== height) {
    const next = ReservedRegions.getRegions();
    setSnapshot({
      width,
      height,
      regions: regionsEqual(snapshot.regions, next) ? snapshot.regions : next
    });
  }

  const value = useMemo(
    () => ({ all: snapshot.regions, active: snapshot.regions.filter((region) => region.active) }),
    [snapshot.regions]
  );

  return (
    <ReservedRegionsContext value={value}>
      <ReservedRegionsView
        {...props}
        onRegionsChange={(event) => {
          const next = event.nativeEvent.regions;
          setSnapshot((previous) =>
            regionsEqual(previous.regions, next) ? previous : { ...previous, regions: next }
          );
        }}
      />
    </ReservedRegionsContext>
  );
}

export function useReservedRegions({ includeInactive = false } = {}): ReservedRegion[] {
  const regions = use(ReservedRegionsContext);
  if (!regions) throw new Error('useReservedRegions must be used inside ReservedRegionsProvider');
  return includeInactive ? regions.all : regions.active;
}

/** Reads the active fold's orientation, since iOS has no posture API. */
export function usePosture(): Posture {
  const fold = useReservedRegions().find((region) => region.kind === 'division');
  return !fold ? 'flat' : fold.frame.height > fold.frame.width ? 'book' : 'tabletop';
}
