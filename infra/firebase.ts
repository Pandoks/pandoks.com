import * as pulumi from '@pulumi/pulumi';
import * as gcp from '@pulumi/gcp';
import { GCP_PROJECT } from './providers.ts';

// NOTE: android.package in templates/mobile/app.json
const MOBILE_TEMPLATE_PACKAGE_NAME = 'com.pandoks.mobiletemplate';

const firebaseApis = Object.entries({
  Firebase: 'firebase.googleapis.com',
  Fcm: 'fcm.googleapis.com',
  Iam: 'iam.googleapis.com',
  ResourceManager: 'cloudresourcemanager.googleapis.com'
}).map(
  ([apiName, service]) =>
    new gcp.projects.Service(`Gcp${apiName}Api`, { project: GCP_PROJECT, service })
);

const firebaseProject = new gcp.firebase.Project(
  'FirebaseProject',
  { project: GCP_PROJECT },
  { dependsOn: firebaseApis }
);

const mobileTemplateAndroidApp = new gcp.firebase.AndroidApp('FirebaseMobileTemplateAndroidApp', {
  project: firebaseProject.project,
  displayName: 'Mobile Template',
  packageName: MOBILE_TEMPLATE_PACKAGE_NAME
});

const pushServiceAccount = new gcp.serviceaccount.Account(
  'FirebasePushServiceAccount',
  { project: GCP_PROJECT, accountId: 'push-service' },
  { dependsOn: firebaseApis }
);

// NOTE: the narrowest predefined role with cloudmessaging.messages.create, which FCM v1 sends need
new gcp.projects.IAMMember('FirebasePushMessagingRole', {
  project: firebaseProject.project,
  role: 'roles/firebasecloudmessaging.admin',
  member: pushServiceAccount.member
});

const pushServiceAccountKey = new gcp.serviceaccount.Key('FirebasePushServiceAccountKey', {
  serviceAccountId: pushServiceAccount.name
});

export const outputs = {
  FirebaseServiceAccountJson: pulumi.secret(
    pushServiceAccountKey.privateKey.apply((privateKey) =>
      Buffer.from(privateKey, 'base64').toString()
    )
  ),
  FirebaseMobileTemplateAndroidConfig: gcp.firebase
    .getAndroidAppConfigOutput({
      project: firebaseProject.project,
      appId: mobileTemplateAndroidApp.appId
    })
    .configFileContents.apply((contents) => Buffer.from(contents, 'base64').toString())
};
