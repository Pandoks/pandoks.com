import { HStack, Image, ProgressView, Spacer, Text, VStack } from '@expo/ui/swift-ui';
import {
  font,
  foregroundStyle,
  frame,
  labelsHidden,
  monospacedDigit,
  multilineTextAlignment,
  padding,
  progressViewStyle,
  tint
} from '@expo/ui/swift-ui/modifiers';
import { type EventSubscription } from 'expo';
import { createLiveActivity, type LiveActivity } from 'expo-widgets';

export type ProgressActivityState = {
  title: string;
  text: string;
  startedAt: number;
  endsAt: number;
};

export type ProgressActivity = {
  update(state: ProgressActivityState): Promise<void>;
  end(finalState?: ProgressActivityState): Promise<void>;
  // NOTE: iOS only; subscribe with addPushTokenListener before calling getPushToken
  getPushToken(): Promise<string | null>;
  addPushTokenListener(listener: (pushToken: string) => void): EventSubscription;
};

export type RecoveredProgressActivity = ProgressActivity & { endsAt?: number };

const ProgressLiveActivity = createLiveActivity<ProgressActivityState>(
  'ProgressActivity',
  (state, environment) => {
    'widget';
    const accent = '#FF9F0A';
    const isDone =
      environment.isStale || Date.now() >= state.endsAt || state.endsAt <= state.startedAt;
    const timerInterval = isDone
      ? undefined
      : { lower: new Date(state.startedAt), upper: new Date(state.endsAt) };
    const title = <Text modifiers={[font({ size: 17, weight: 'semibold' })]}>{state.title}</Text>;
    const description = (
      <Text
        modifiers={[
          font({ size: 15 }),
          foregroundStyle({ type: 'hierarchical', style: 'secondary' })
        ]}
      >
        {state.text}
      </Text>
    );
    const countdown = (size: number, width: number) => (
      <Text
        timerInterval={timerInterval}
        modifiers={[
          font({ size, weight: 'semibold' }),
          monospacedDigit(),
          foregroundStyle(accent),
          multilineTextAlignment('trailing'),
          frame({ width, alignment: 'trailing' })
        ]}
      >
        Done
      </Text>
    );
    const progress = (
      <ProgressView
        value={isDone ? 1 : undefined}
        timerInterval={timerInterval}
        countsDown={false}
        modifiers={[progressViewStyle('linear'), tint(accent), labelsHidden()]}
      />
    );
    const icon = <Image systemName="timer" color={accent} />;

    return {
      banner: (
        <VStack alignment="leading" spacing={8} modifiers={[padding({ all: 16 })]}>
          <HStack>
            {title}
            <Spacer />
            {countdown(17, 64)}
          </HStack>
          {description}
          {progress}
        </VStack>
      ),
      compactLeading: icon,
      compactTrailing: countdown(15, 44),
      minimal: icon,
      expandedLeading: (
        <HStack spacing={6} modifiers={[padding({ leading: 8 })]}>
          {icon}
          {title}
        </HStack>
      ),
      expandedTrailing: countdown(17, 64),
      expandedBottom: (
        <VStack alignment="leading" spacing={8} modifiers={[padding({ horizontal: 8 })]}>
          {description}
          {progress}
        </VStack>
      )
    };
  }
);

function ignoreMissing<T>(promise: Promise<T>, fallback: T): Promise<T> {
  return promise.catch((error: unknown) => {
    if (
      typeof error === 'object' &&
      error !== null &&
      'code' in error &&
      error.code === 'ERR_LIVE_ACTIVITY_NOT_FOUND'
    ) {
      return fallback;
    }
    throw error;
  });
}

function toProgressActivity(liveActivity: LiveActivity<ProgressActivityState>): ProgressActivity {
  return {
    update: (state) => ignoreMissing(liveActivity.update(state, new Date(state.endsAt)), undefined),
    end: (finalState) =>
      ignoreMissing(
        finalState ? liveActivity.end('default', finalState) : liveActivity.end('immediate'),
        undefined
      ),
    getPushToken: () => ignoreMissing(liveActivity.getPushToken(), null),
    addPushTokenListener: (listener) =>
      liveActivity.addPushTokenListener(({ pushToken }) => listener(pushToken))
  };
}

export function startProgressActivity(state: ProgressActivityState): Promise<ProgressActivity> {
  return new Promise((resolve) => {
    resolve(
      toProgressActivity(ProgressLiveActivity.start(state, undefined, new Date(state.endsAt)))
    );
  });
}

export function getProgressActivities(): Promise<RecoveredProgressActivity[]> {
  return new Promise((resolve) => {
    resolve(ProgressLiveActivity.getInstances().map(toProgressActivity));
  });
}
