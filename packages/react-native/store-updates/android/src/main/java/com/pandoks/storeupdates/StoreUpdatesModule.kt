package com.pandoks.storeupdates

import android.app.Activity
import android.content.Context
import com.google.android.play.core.appupdate.AppUpdateManagerFactory
import com.google.android.play.core.appupdate.AppUpdateOptions
import com.google.android.play.core.install.InstallStateUpdatedListener
import com.google.android.play.core.install.model.ActivityResult
import com.google.android.play.core.install.model.AppUpdateType
import com.google.android.play.core.install.model.InstallStatus
import com.google.android.play.core.install.model.UpdateAvailability
import expo.modules.kotlin.Promise
import expo.modules.kotlin.exception.CodedException
import expo.modules.kotlin.modules.Module
import expo.modules.kotlin.modules.ModuleDefinition

class StoreUpdatesModule : Module() {
  private val appUpdateManager by lazy { AppUpdateManagerFactory.create(requireNotNull(appContext.reactContext)) }

  // NOTE: persisted so an immediate update resumes after Play recreates the app
  private val preferences by lazy {
    requireNotNull(appContext.reactContext).getSharedPreferences("store-updates", Context.MODE_PRIVATE)
  }

  // NOTE: completing a flexible update installs it and restarts the app
  private val installListener = InstallStateUpdatedListener { installState ->
    if (installState.installStatus() == InstallStatus.DOWNLOADED) appUpdateManager.completeUpdate()
  }

  override fun definition() = ModuleDefinition {
    Name("StoreUpdates")

    OnCreate { appUpdateManager.registerListener(installListener) }

    OnDestroy { appUpdateManager.unregisterListener(installListener) }

    // NOTE: resumes updates stalled while the app was in the background
    OnActivityEntersForeground {
      appUpdateManager.appUpdateInfo.addOnSuccessListener { appUpdateInfo ->
        if (appUpdateInfo.updateAvailability() != UpdateAvailability.DEVELOPER_TRIGGERED_UPDATE_IN_PROGRESS) {
          preferences.edit().remove("immediateUpdateStarted").apply()
        }
        if (appUpdateInfo.installStatus() == InstallStatus.DOWNLOADED) {
          appUpdateManager.completeUpdate()
        } else if (
          preferences.getBoolean("immediateUpdateStarted", false) &&
          appUpdateInfo.updateAvailability() == UpdateAvailability.DEVELOPER_TRIGGERED_UPDATE_IN_PROGRESS
        ) {
          val activity = appContext.currentActivity ?: return@addOnSuccessListener
          appUpdateManager.startUpdateFlow(
            appUpdateInfo,
            activity,
            AppUpdateOptions.defaultOptions(AppUpdateType.IMMEDIATE)
          )
        }
      }
    }

    AsyncFunction("checkForStoreUpdate") { promise: Promise ->
      appUpdateManager.appUpdateInfo
        .addOnSuccessListener { appUpdateInfo ->
          if (appUpdateInfo.updateAvailability() == UpdateAvailability.UPDATE_AVAILABLE) {
            promise.resolve(
              mapOf("available" to true, "storeVersion" to appUpdateInfo.availableVersionCode().toString())
            )
          } else {
            promise.resolve(mapOf("available" to false))
          }
        }
        .addOnFailureListener { exception -> promise.reject(CodedException(exception)) }
    }

    AsyncFunction("startStoreUpdate") { mode: String, promise: Promise ->
      val updateType = when (mode) {
        "immediate" -> AppUpdateType.IMMEDIATE
        "flexible" -> AppUpdateType.FLEXIBLE
        else -> {
          promise.reject(CodedException("Unknown store update mode: $mode"))
          return@AsyncFunction
        }
      }
      appUpdateManager.appUpdateInfo
        .onSuccessTask { appUpdateInfo ->
          check(appUpdateInfo.isUpdateTypeAllowed(updateType)) { "Play doesn't allow a $mode update now" }
          preferences.edit().putBoolean("immediateUpdateStarted", updateType == AppUpdateType.IMMEDIATE).apply()
          appUpdateManager.startUpdateFlow(
            appUpdateInfo,
            appContext.throwingActivity,
            AppUpdateOptions.defaultOptions(updateType)
          )
        }
        .addOnSuccessListener { resultCode ->
          if (resultCode != Activity.RESULT_OK) {
            preferences.edit().remove("immediateUpdateStarted").apply()
          }
          if (resultCode == ActivityResult.RESULT_IN_APP_UPDATE_FAILED) {
            promise.reject(CodedException("The Play update failed"))
          } else {
            promise.resolve()
          }
        }
        .addOnFailureListener { exception ->
          if (updateType == AppUpdateType.IMMEDIATE) {
            preferences.edit().remove("immediateUpdateStarted").apply()
          }
          promise.reject(CodedException(exception))
        }
    }
  }
}
