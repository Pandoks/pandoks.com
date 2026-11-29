export interface SpeechModel {
  neuronsPerAudioMinute: number;
  transcribe(
    audio: { body: ReadableStream; contentType: string },
    keyterms: string[]
  ): Promise<{ transcript: string; durationSeconds: number }>;
}

export class UnsupportedAudioError extends Error {}

export class AllowanceExhaustedError extends Error {}
