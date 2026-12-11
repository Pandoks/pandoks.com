package com.pandoks.liveupdates

import android.app.AlarmManager
import android.app.NotificationManager
import android.app.PendingIntent
import android.appwidget.AppWidgetManager
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.os.Bundle
import androidx.core.app.NotificationChannelCompat
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.glance.appwidget.AppWidgetId
import expo.modules.kotlin.modules.Module
import expo.modules.kotlin.modules.ModuleDefinition
import expo.modules.kotlin.records.Field
import expo.modules.kotlin.records.Record
import expo.modules.widgets.ExpoWidgetsAppWidgetProvider
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch

private const val CHANNEL_ID = "live_updates"
private const val EXTRA_ENDS_AT = "endsAt"
private const val EXTRA_LIVE_UPDATE = "com.pandoks.liveupdates.LIVE_UPDATE"
private const val REQUEST_CODE_ALARM = 0
private const val REQUEST_CODE_DELETE = 1

private val lock = Any()
private val endedIds = mutableSetOf<String>()
private val latestEndsAt = mutableMapOf<String, Long>()

class ProgressActivityState : Record {
  @Field val title: String = ""
  @Field val text: String = ""
  @Field val startedAt: Long = 0
  @Field val endsAt: Long = 0
}

// NOTE: the id in the data URI keeps each activity's PendingIntent distinct, since extras don't
private fun reloadPendingIntent(context: Context, id: String, endsAt: Long, requestCode: Int, flags: Int) =
  PendingIntent.getBroadcast(
    context,
    requestCode,
    Intent(context, ReloadWidgetsReceiver::class.java)
      .setData(Uri.fromParts("activity", id, null))
      .putExtra(EXTRA_ENDS_AT, endsAt),
    PendingIntent.FLAG_IMMUTABLE or flags,
  )

private fun cancelWidgetsReload(context: Context, id: String) {
  val existing = reloadPendingIntent(context, id, 0L, REQUEST_CODE_ALARM, PendingIntent.FLAG_NO_CREATE) ?: return
  context.getSystemService(AlarmManager::class.java)?.cancel(existing)
  existing.cancel()
}

// NOTE: an inexact alarm, which Doze can defer
private fun scheduleWidgetsReload(context: Context, id: String, endsAt: Long) {
  cancelWidgetsReload(context, id)
  context.getSystemService(AlarmManager::class.java)
    ?.set(
      AlarmManager.RTC,
      endsAt,
      reloadPendingIntent(context, id, endsAt, REQUEST_CODE_ALARM, PendingIntent.FLAG_UPDATE_CURRENT),
    )
}

// NOTE: Android widgets have no timeline, so rerender them when the notification times out or is dismissed
class ReloadWidgetsReceiver : BroadcastReceiver() {
  override fun onReceive(context: Context, intent: Intent) {
    val id = intent.data?.schemeSpecificPart
    if (!id.isNullOrEmpty()) {
      synchronized(lock) {
        if (id !in endedIds) {
          val endsAt = maxOf(intent.getLongExtra(EXTRA_ENDS_AT, 0L), latestEndsAt[id] ?: 0L)
          if (System.currentTimeMillis() < endsAt) scheduleWidgetsReload(context, id, endsAt)
        }
      }
    }

    // TODO: expo-widgets keeps reload internal; Glance needs refresh while open (https://github.com/expo/peek/blob/20d8a4e5a1700d270a78f8c9baabc4a9c360b035/peek-emittables/src/main/kotlin/io/github/expo/peek/emittables/PeekEmittableAppWidget.kt#L47-L58)
    val pendingResult = goAsync()
    val appContext = context.applicationContext
    CoroutineScope(Dispatchers.Default).launch {
      try {
        val manager = AppWidgetManager.getInstance(appContext)
        for (provider in manager.installedProviders) {
          if (provider.provider.packageName != appContext.packageName) continue
          val widget = runCatching {
            Class.forName(provider.provider.className).getDeclaredConstructor().newInstance() as? ExpoWidgetsAppWidgetProvider
          }.getOrNull()?.glanceAppWidget ?: continue
          manager.getAppWidgetIds(provider.provider).forEach { widgetId -> runCatching { widget.refresh(appContext, AppWidgetId(widgetId)) } }
        }
      } finally {
        pendingResult.finish()
      }
    }
  }
}

class LiveUpdatesModule : Module() {
  override fun definition() = ModuleDefinition {
    Name("LiveUpdates")

    AsyncFunction("start") { id: String, state: ProgressActivityState ->
      val context = appContext.applicationContext
      val notifications = NotificationManagerCompat.from(context)
      if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
        val channel = NotificationChannelCompat.Builder(CHANNEL_ID, NotificationManagerCompat.IMPORTANCE_DEFAULT).setName("Live updates").build()
        notifications.createNotificationChannel(channel)
      }
      val channelEnabled = Build.VERSION.SDK_INT < Build.VERSION_CODES.O ||
        notifications.getNotificationChannelCompat(CHANNEL_ID)?.importance != NotificationManagerCompat.IMPORTANCE_NONE
      check(notifications.areNotificationsEnabled() && channelEnabled) { "Notifications are disabled" }
      synchronized(lock) {
        endedIds.remove(id)
        latestEndsAt[id] = state.endsAt
        cancelWidgetsReload(context, id)
        post(context, id, state)
      }
    }

    AsyncFunction("update") { id: String, state: ProgressActivityState ->
      val context = appContext.applicationContext
      synchronized(lock) {
        if (id in endedIds) return@synchronized
        latestEndsAt[id] = state.endsAt
        cancelWidgetsReload(context, id)
        // NOTE: users can dismiss ongoing notifications on Android 14+, and Live Updates must not repost them
        if (activeNotifications(context).any { notification -> notification.tag == id && notification.id == 0 }) {
          post(context, id, state)
        } else if (System.currentTimeMillis() < state.endsAt) {
          scheduleWidgetsReload(context, id, state.endsAt)
        }
      }
    }

    AsyncFunction("end") { id: String ->
      val context = appContext.applicationContext
      synchronized(lock) {
        endedIds.add(id)
        latestEndsAt.remove(id)
        context.getSystemService(NotificationManager::class.java)?.cancel(id, 0)
        cancelWidgetsReload(context, id)
      }
    }

    AsyncFunction("active") {
      activeNotifications(appContext.applicationContext).mapNotNull { notification ->
        val tag = notification.tag ?: return@mapNotNull null
        if (notification.id != 0 || !notification.notification.extras.getBoolean(EXTRA_LIVE_UPDATE)) return@mapNotNull null
        mapOf("id" to tag, "endsAt" to notification.notification.`when`)
      }
    }
  }

  private fun activeNotifications(context: Context) =
    context.getSystemService(NotificationManager::class.java)?.activeNotifications ?: emptyArray()

  // NOTE: NotificationCompat.ProgressStyle is a promoted Live Update on Android 16+ and a plain progress bar before
  private fun post(context: Context, id: String, state: ProgressActivityState) {
    val now = System.currentTimeMillis()
    val duration = (state.endsAt - state.startedAt).coerceIn(1L, Int.MAX_VALUE.toLong()).toInt()
    val elapsed = if (now >= state.endsAt) duration else (now - state.startedAt).coerceIn(0L, duration.toLong()).toInt()
    val openApp = context.packageManager.getLaunchIntentForPackage(context.packageName)?.let { launchIntent ->
      PendingIntent.getActivity(context, 0, launchIntent, PendingIntent.FLAG_IMMUTABLE)
    }
    val style = NotificationCompat.ProgressStyle()
      .setProgressSegments(listOf(NotificationCompat.ProgressStyle.Segment(duration)))
      .setProgress(elapsed)
    val builder = NotificationCompat.Builder(context, CHANNEL_ID)
      .setSmallIcon(R.drawable.live_update_icon)
      .setContentTitle(state.title)
      .setContentText(state.text)
      .setContentIntent(openApp)
      .setDeleteIntent(
        reloadPendingIntent(context, id, state.endsAt, REQUEST_CODE_DELETE, PendingIntent.FLAG_UPDATE_CURRENT),
      )
      .addExtras(Bundle(1).apply { putBoolean(EXTRA_LIVE_UPDATE, true) })
      // NOTE: setTimeoutAfter needs Android 8+, so older notifications stay user-dismissible
      .setOngoing(Build.VERSION.SDK_INT >= Build.VERSION_CODES.O)
      .setOnlyAlertOnce(true)
      .setRequestPromotedOngoing(true)
      .setWhen(state.endsAt)
      .setUsesChronometer(true)
      .setChronometerCountDown(true)
      .setStyle(style)
    if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
      // NOTE: Android ignores a nonpositive timeout, so an activity past endsAt times out now
      builder.setTimeoutAfter((state.endsAt - now).coerceAtLeast(1L))
    }
    context.getSystemService(NotificationManager::class.java)?.notify(id, 0, builder.build())
  }
}
