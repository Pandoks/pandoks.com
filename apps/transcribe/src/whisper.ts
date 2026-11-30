import { AllowanceExhaustedError, UnsupportedAudioError, type SpeechModel } from './speech-model';

export function whisperLargeV3Turbo(ai: Ai): SpeechModel {
  return {
    neuronsPerAudioMinute: 46.63,
    async transcribe(audio, keyterms) {
      let output: Ai_Cf_Openai_Whisper_Large_V3_Turbo_Output;
      try {
        output = await ai.run('@cf/openai/whisper-large-v3-turbo', {
          audio,
          ...(keyterms.length > 0 ? { initial_prompt: `${keyterms.join(', ')}.` } : {})
        });
      } catch (error) {
        if (error instanceof Error) {
          if (error.message.includes('Failed to decode audio file')) {
            throw new UnsupportedAudioError(error.message, { cause: error });
          }
          if (/^(3036:|4006:.*daily free allocation)/.test(error.message)) {
            throw new AllowanceExhaustedError(error.message, { cause: error });
          }
        }
        throw error;
      }

      return {
        transcript: output.text,
        durationSeconds: output.transcription_info?.duration ?? 0
      };
    }
  };
}
