import { withSettingsGradle } from 'expo/config-plugins';

/** @type {import('expo/config-plugins').ConfigPlugin<{ wearApp: string }>} */
export default function withWatch(config, options) {
  const wearApp = options?.wearApp;
  if (typeof wearApp !== 'string' || wearApp.trim() === '' || /[\r\n]/.test(wearApp)) {
    throw new Error(
      '@pandoks.com/react-native-watch requires a single-line non-empty string "wearApp" option'
    );
  }

  const escapedPath = wearApp.replace(/\\/g, '\\\\').replace(/'/g, "\\'");
  const projectDirectoryLine = `project(':wear').projectDir = new File(rootDir.parentFile, '${escapedPath}')`;

  return withSettingsGradle(config, (settingsConfig) => {
    let { contents } = settingsConfig.modResults;
    if (!/^\s*include\b[^\n]*['"]:wear['"]/m.test(contents)) {
      contents = `${contents.trimEnd()}\n\ninclude ':wear'\n`;
    }
    const projectDirectoryPattern = /^project\(['"]:wear['"]\)\.projectDir\s*=.*$/m;
    contents = projectDirectoryPattern.test(contents)
      ? contents.replace(projectDirectoryPattern, () => projectDirectoryLine)
      : `${contents.trimEnd()}\n${projectDirectoryLine}\n`;
    settingsConfig.modResults.contents = contents;
    return settingsConfig;
  });
}
