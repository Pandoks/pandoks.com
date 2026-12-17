import { SSMClient, PutParameterCommand } from '@aws-sdk/client-ssm';
import type { APIGatewayProxyEventV2, APIGatewayProxyStructuredResultV2 } from 'aws-lambda';
import { createHmac, timingSafeEqual } from 'node:crypto';
import type { LambdaRuntimeEnvironment, NotionWebhookEnvironment } from '../../env';
import { handleNotionBlogSync } from './gh-blog-sync';
import { handleTextReminder } from './text-reminder';

const env = process.env as NotionWebhookEnvironment & LambdaRuntimeEnvironment;
const ssmClient = new SSMClient({});

export type NotionWebhookEvent = {
  id: string;
  type: string;
  timestamp: string;
  workspace_id: string;
  subscription_id: string;
  integration_id: string;
  attempt_number: number;
  entity: {
    id: string;
    type: string;
  };
  data: Record<string, unknown>;
  verification_token?: string;
};

export const webhookHandler = async (
  event: APIGatewayProxyEventV2
): Promise<APIGatewayProxyStructuredResultV2> => {
  if (event.requestContext.http.method !== 'POST') {
    return { statusCode: 405, body: 'Method Not Allowed' };
  }

  if (!event.body) return { statusCode: 400, body: 'Bad Request' };

  let body: NotionWebhookEvent;
  try {
    body = JSON.parse(event.body) as NotionWebhookEvent;
  } catch {
    return { statusCode: 400, body: 'Bad Request' };
  }

  /** INITIALIZE WEBHOOK WITH NOTION */
  if (body.verification_token) {
    const parameterName = '/tmp/notion-verification-token';
    await ssmClient.send(
      new PutParameterCommand({
        Name: parameterName,
        Value: body.verification_token,
        Type: 'SecureString',
        Overwrite: true
      })
    );

    const parameterUrl = `https://console.aws.amazon.com/systems-manager/parameters/${encodeURIComponent(
      encodeURIComponent(parameterName)
    )}/description?region=${env.AWS_REGION}`;
    const domainLabels = env.DOMAIN.split('.');
    const isProduction = domainLabels.length === 3;
    const stack = isProduction ? 'production' : domainLabels[1];
    const awsProfileFlag = isProduction ? '--profile pandoks-production ' : '';
    const pulumiPrefix = isProduction
      ? "AWS_PROFILE=pandoks-production PULUMI_BACKEND_URL='s3://pandoks-pulumi-state?endpoint=3c8d5c4cf3f877d2b7e81dd40485bdc5.r2.cloudflarestorage.com&region=auto&s3ForcePathStyle=true&awssdk=v2&profile=pandoks-pulumi-state' "
      : '';
    const actionHeader = isProduction
      ? '[ACTION] Set the stack secret, then merge Pulumi.production.yaml to main through a PR:'
      : `[ACTION] Set the stack secret on ${stack}:`;

    console.log(
      [
        '=== NOTION WEBHOOK VERIFICATION TOKEN CAPTURED ===',
        '',
        '[URL] Open this in AWS Console:',
        parameterUrl,
        '',
        actionHeader,
        `token=$(aws ssm get-parameter ${awsProfileFlag}--region ${env.AWS_REGION} --name ${parameterName} --with-decryption --query Parameter.Value --output text) && [ -n "$token" ] && printf '%s' "$token" | ${pulumiPrefix}pulumi config set --secret --stack ${stack} NotionWebhookVerificationToken`,
        '',
        '[REMINDER] Delete the temporary SSM parameter after the secret is set.'
      ].join('\n')
    );

    return { statusCode: 200, body: 'OK' };
  }

  /** AUTHENTICATION */
  const signature = event.headers['x-notion-signature'] ?? event.headers['X-Notion-Signature'];
  if (!signature) return { statusCode: 401, body: 'Unauthorized' };

  const provided = signature.replace('sha256=', '');
  const expected = createHmac('sha256', env.NOTION_WEBHOOK_VERIFICATION_TOKEN)
    .update(event.body)
    .digest('hex');
  const providedBuffer = Buffer.from(provided, 'hex');
  const expectedBuffer = Buffer.from(expected, 'hex');
  if (
    providedBuffer.length !== expectedBuffer.length ||
    !timingSafeEqual(providedBuffer, expectedBuffer)
  ) {
    return { statusCode: 401, body: 'Unauthorized' };
  }

  /** ROUTE TO FEATURE HANDLERS */
  // WARNING: Handlers MUST be idempotent — Notion retries the webhook on non-200 responses,
  // so any handler that succeeded will re-run on the next attempt.
  const results = await Promise.allSettled([
    handleTextReminder(body),
    handleNotionBlogSync(body)
    // Add new feature handlers here
  ]);

  const failures = results.filter(
    (result): result is PromiseRejectedResult => result.status === 'rejected'
  );
  if (failures.length) {
    for (const failure of failures) {
      console.error('Notion webhook handler failed', {
        eventType: body.type,
        pageId: body.entity.id,
        error: failure.reason as unknown
      });
    }
  }

  if (failures.length) {
    return { statusCode: 500, body: 'Internal Server Error' };
  }

  return { statusCode: 200, body: 'OK' };
};
