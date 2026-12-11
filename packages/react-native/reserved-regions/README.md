# React Native Reserved Regions

Folds and camera cutouts as reserved regions for iPhone Duo and Android foldables, in an
[Expo module](https://docs.expo.dev/modules/module-api). For the hinge angle, use
[`expo-hinge`](https://docs.expo.dev/versions/latest/sdk/hinge/).

```tsx
<ReservedRegionsProvider style={{ flex: 1 }}>{children}</ReservedRegionsProvider>;

const regions = useReservedRegions(); // [{ kind: 'division', frame: { x, y, width, height }, active: true }]
const posture = usePosture(); // 'flat' | 'book' | 'tabletop'
```

- A `division` is a fold and an `occlusion` is something covering the screen, such as a camera
  cutout, the Dynamic Island, or the iPhone Duo's side status bar. Frames are in window coordinates,
  so compare them with `measureInWindow`; iOS frames include UIKit's margins around the region.
  `useReservedRegions` returns active regions; pass `{ includeInactive: true }` for the rest, such
  as a fully open fold or the iPhone Duo's idle inner camera.
- `usePosture` is `book` for an active vertical fold, `tabletop` for a horizontal one, and `flat`
  otherwise. On Android a fold is active while half-open and a dual-screen hinge always, so a flat
  dual-screen phone reads as `book`; iOS has no posture API, so it reads only the fold's
  orientation.
- The provider calls `getRegions()` synchronously on its first render and whenever the window
  resizes, then listens for changes from its native view. On iOS 27.1+ (built with Xcode 27.1+),
  `getRegions()` queries UIKit's `reservedRegions(kind:)` on the main thread and the view reports
  changes from `updateConstraints` and `layoutSubviews`; earlier iOS versions and older SDK builds
  report no regions. On Android, `getRegions()` returns the latest UI-thread snapshot built from
  Jetpack WindowManager's `FoldingFeature` plus display cutouts (refreshed on lifecycle, layout,
  insets, and `windowLayoutInfo` updates, and cleared on teardown). From WindowManager Extensions
  level 9 (Android 16 QPR2), each UI-thread refresh reads `getCurrentWindowLayoutInfo` directly;
  before that, it reuses the folds last collected by the view, so the initial snapshot can lag until
  WindowManager emits.

Mount one provider at the app's root. Test folds on an Android foldable emulator with
`adb emu fold`, `adb emu unfold`, `adb emu sensor set hinge-angle0 90` for half-open, and
`adb emu rotate` for tabletop.
