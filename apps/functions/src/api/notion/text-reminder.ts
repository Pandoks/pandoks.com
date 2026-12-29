import {
  ConflictException,
  CreateScheduleCommand,
  DeleteScheduleCommand,
  SchedulerClient,
  UpdateScheduleCommand
} from '@aws-sdk/client-scheduler';
import { Client, isFullPage } from '@notionhq/client';
import type { PageObjectResponse } from '@notionhq/client';
import { createHash } from 'node:crypto';
import type { NotionWebhookEnvironment } from '../../env';
import { PHONE_NUMBER_MAPPINGS, type Users } from '../../lib/pii';
import type { NotionWebhookEvent } from './webhook';

const env = process.env as NotionWebhookEnvironment;
const notion = new Client({ auth: env.NOTION_API_KEY, notionVersion: '2026-03-11' });
const schedulerClient = new SchedulerClient({});
const ALL_PHONE_NUMBERS = [...new Set(Object.values(PHONE_NUMBER_MAPPINGS))];
const NAME_PROPERTY_KEYS = ['Assigned To', 'Person', 'Assignee'];

const ONE_MINUTE = 60_000;

function scheduleName(pageId: string, phoneNumber: string): string {
  const phoneHash = createHash('sha256').update(phoneNumber).digest('hex');
  const prefix = `schedule-notion-text-${pageId}-`;
  return `${prefix}${phoneHash.slice(0, 64 - prefix.length)}`;
}

async function upsertSchedule(
  name: string,
  scheduleTime: string,
  input: string,
  phoneNumber: string
): Promise<void> {
  try {
    await schedulerClient.send(
      new CreateScheduleCommand({
        Name: name,
        FlexibleTimeWindow: { Mode: 'OFF' },
        ScheduleExpression: `at(${scheduleTime})`,
        State: 'ENABLED',
        GroupName: env.SCHEDULER_GROUP_NAME,
        ActionAfterCompletion: 'DELETE',
        Target: {
          Arn: env.TEXT_FUNCTION_ARN,
          RoleArn: env.SCHEDULER_INVOKE_ROLE_ARN,
          Input: input
        }
      })
    );
    console.log(`Created Notion reminder schedule: ${name} (***${phoneNumber.slice(-4)})`);
  } catch (e) {
    if (e instanceof ConflictException) {
      await schedulerClient.send(
        new UpdateScheduleCommand({
          Name: name,
          FlexibleTimeWindow: { Mode: 'OFF' },
          ScheduleExpression: `at(${scheduleTime})`,
          State: 'ENABLED',
          GroupName: env.SCHEDULER_GROUP_NAME,
          ActionAfterCompletion: 'DELETE',
          Target: {
            Arn: env.TEXT_FUNCTION_ARN,
            RoleArn: env.SCHEDULER_INVOKE_ROLE_ARN,
            Input: input
          }
        })
      );
      console.log(`Updated Notion reminder schedule: ${name} (***${phoneNumber.slice(-4)})`);
    } else {
      throw e;
    }
  }
}

// NOTE: wait for every call even if one fails; Lambda resumes unfinished ones during a later event
async function waitForAll(calls: Promise<void>[]): Promise<void> {
  for (const call of calls) {
    call.catch((error: unknown) => console.error('Notion reminder schedule call failed', error));
  }
  await Promise.allSettled(calls);
  await Promise.all(calls);
}

async function deleteSchedules(pageId: string, phoneNumbers: string[]): Promise<void> {
  await waitForAll(phoneNumbers.map((phone) => deleteSchedule(scheduleName(pageId, phone))));
}

export async function handleTextReminder(body: NotionWebhookEvent): Promise<void> {
  const pageId = body.entity.id;

  if (body.type === 'page.properties_updated' || body.type === 'page.created') {
    const response = await notion.pages.retrieve({ page_id: pageId });
    if (!isFullPage(response)) return;

    const notificationTime =
      response.properties['Notification Time']?.type === 'date'
        ? response.properties['Notification Time'].date?.start
        : undefined;
    const fiveMinutes = 5 * ONE_MINUTE;
    if (!notificationTime || new Date(notificationTime).getTime() + fiveMinutes < Date.now()) {
      await deleteSchedules(pageId, ALL_PHONE_NUMBERS);
      return;
    }

    let peopleProperty:
      Extract<PageObjectResponse['properties'][string], { type: 'people' }> | undefined;
    for (const key of NAME_PROPERTY_KEYS) {
      const candidate = response.properties[key];
      if (candidate?.type === 'people') {
        peopleProperty = candidate;
        break;
      }
    }

    const knownUsers = Object.keys(PHONE_NUMBER_MAPPINGS) as Users[];
    const users =
      peopleProperty?.people.flatMap((personOrGroup): Users[] => {
        const name =
          'name' in personOrGroup && typeof personOrGroup.name === 'string'
            ? personOrGroup.name
            : undefined;
        return name && knownUsers.includes(name as Users) ? [name as Users] : [];
      }) ?? [];

    const phoneNumbers = [...new Set(users.map((user) => PHONE_NUMBER_MAPPINGS[user]))];
    if (!phoneNumbers.length) {
      await deleteSchedules(pageId, ALL_PHONE_NUMBERS);
      return;
    }

    let titleProperty:
      Extract<PageObjectResponse['properties'][string], { type: 'title' }> | undefined;
    for (const property of Object.values(response.properties)) {
      if (property.type === 'title') {
        titleProperty = property;
        break;
      }
    }

    const message = ['🚨 Notion Reminder:'];
    const title = titleProperty?.title[0]?.plain_text;
    if (title) message.push(title);
    message.push(response.url);
    const messageText = message.join('\n');

    const scheduleTime = new Date(
      Math.max(new Date(notificationTime).getTime(), Date.now() + fiveMinutes)
    )
      .toISOString()
      .split('.')[0];

    await waitForAll(
      phoneNumbers.map((phoneNumber) => {
        const name = scheduleName(pageId, phoneNumber);
        const input = JSON.stringify({ phoneNumber, message: messageText });
        return upsertSchedule(name, scheduleTime, input, phoneNumber);
      })
    );

    await deleteSchedules(
      pageId,
      ALL_PHONE_NUMBERS.filter((phone) => !phoneNumbers.includes(phone))
    );
  } else if (body.type === 'page.deleted') {
    await deleteSchedules(pageId, ALL_PHONE_NUMBERS);
  }
}

const deleteSchedule = async (name: string) => {
  try {
    await schedulerClient.send(
      new DeleteScheduleCommand({
        Name: name,
        GroupName: env.SCHEDULER_GROUP_NAME
      })
    );
    console.log(`Deleted Notion reminder schedule: ${name}`);
  } catch (e) {
    if (e instanceof Error && e.name === 'ResourceNotFoundException') return;
    throw e;
  }
};
