import { AllowanceExhaustedError, UnsupportedAudioError, type SpeechModel } from './speech-model';

const MODEL = '@cf/deepgram/nova-3';
const MAX_KEYTERMS = 50;
const NEURONS_PER_AUDIO_MINUTE = 472.73;

export function createNova3(ai: Ai): SpeechModel {
  return {
    neuronsPerAudioMinute: NEURONS_PER_AUDIO_MINUTE,
    async transcribe(audio, keyterms) {
      const keyterm = keyterms.slice(-MAX_KEYTERMS).join(', ');

      let output: Ai_Cf_Deepgram_Nova_3_Output;
      try {
        output = await ai.run(MODEL, {
          audio,
          smart_format: true,
          ...(keyterm ? { keyterm } : {})
        });
      } catch (error) {
        if (error instanceof Error) {
          if (error.message.includes('corrupt or unsupported data')) {
            throw new UnsupportedAudioError(error.message, { cause: error });
          }
          if (/^(3036:|4006:.*daily free allocation)/.test(error.message)) {
            throw new AllowanceExhaustedError(error.message, { cause: error });
          }
        }
        throw error;
      }

      const alternative = output.results?.channels?.[0]?.alternatives?.[0];
      const transcript = alternative?.transcript ?? '';
      // NOTE: Workers AI Nova-3 omits a top-level duration field.
      const durationSeconds = alternative?.words?.at(-1)?.end ?? 0;

      return { transcript, durationSeconds };
    }
  };
}
