package com.pandoks.storeupdates

import android.content.Context
import android.content.IntentSender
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
import expo.modules.kotlin.types.Enumerable
import java.util.concurrent.atomic.AtomicReference

enum class UpdateMode(val value: String) : Enumerable {
  FLEXIBLE("flexible"),
  IMMEDIATE("immediate"),
}

class StoreUpdatesModule : Module() {
  private val appUpdateManager by lazy { AppUpdateManagerFactory.create(appContext.applicationContext) }

  // NOTE: persisted so an immediate update resumes after Play recreates the app
  private val preferences by lazy {
    appContext.applicationContext.getSharedPreferences("store-updates", Context.MODE_PRIVATE)
  }

  private val pendingPromise = AtomicReference<Promise?>(null)

  // NOTE: completing a flexible update installs it and restarts the app
  private val installListener = InstallStateUpdatedListener { installState ->
    if (installState.installStatus() == InstallStatus.DOWNLOADED) appUpdateManager.completeUpdate()
  }

  override fun definition() = ModuleDefinition {
    Name("StoreUpdates")

    OnCreate { appUpdateManager.registerListener(installListener) }

    OnDestroy {
      appUpdateManager.unregisterListener(installListener)
      pendingPromise.getAndSet(null)?.reject(CodedException("Store update interrupted"))
    }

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
          try {
            if (
              !appUpdateManager.startUpdateFlowForResult(
                appUpdateInfo,
                activity,
                AppUpdateOptions.defaultOptions(AppUpdateType.IMMEDIATE),
                UPDATE_REQUEST_CODE
              )
            ) {
              preferences.edit().remove("immediateUpdateStarted").apply()
              pendingPromise.getAndSet(null)?.reject(CodedException("Failed to resume the Play update"))
            }
          } catch (exception: IntentSender.SendIntentException) {
            preferences.edit().remove("immediateUpdateStarted").apply()
            pendingPromise.getAndSet(null)?.reject(CodedException(exception))
          }
        }
      }
    }

    OnActivityResult { _, payload ->
      if (payload.requestCode != UPDATE_REQUEST_CODE) return@OnActivityResult
      preferences.edit().remove("immediateUpdateStarted").apply()
      val promise = pendingPromise.getAndSet(null) ?: return@OnActivityResult
      if (payload.resultCode == ActivityResult.RESULT_IN_APP_UPDATE_FAILED) {
        promise.reject(CodedException("The Play update failed"))
      } else {
        promise.resolve()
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

    AsyncFunction("startStoreUpdate") { mode: UpdateMode, promise: Promise ->
      if (!pendingPromise.compareAndSet(null, promise)) {
        promise.reject(CodedException("A store update is already in progress"))
        return@AsyncFunction
      }
      val updateType = when (mode) {
        UpdateMode.IMMEDIATE -> AppUpdateType.IMMEDIATE
        UpdateMode.FLEXIBLE -> AppUpdateType.FLEXIBLE
      }
      appUpdateManager.appUpdateInfo
        .addOnSuccessListener { appUpdateInfo ->
          if (pendingPromise.get() !== promise) return@addOnSuccessListener
          try {
            check(appUpdateInfo.isUpdateTypeAllowed(updateType)) {
              val article = if (mode == UpdateMode.IMMEDIATE) "an" else "a"
              "Play doesn't allow $article ${mode.value} update now"
            }
            val activity = appContext.throwingActivity
            if (updateType == AppUpdateType.IMMEDIATE) {
              preferences.edit().putBoolean("immediateUpdateStarted", true).apply()
            } else {
              preferences.edit().remove("immediateUpdateStarted").apply()
            }
            val started = appUpdateManager.startUpdateFlowForResult(
              appUpdateInfo,
              activity,
              AppUpdateOptions.defaultOptions(updateType),
              UPDATE_REQUEST_CODE
            )
            if (!started) {
              if (updateType == AppUpdateType.IMMEDIATE) {
                preferences.edit().remove("immediateUpdateStarted").apply()
              }
              if (pendingPromise.compareAndSet(promise, null)) {
                promise.reject(CodedException("Failed to start the Play update"))
              }
            }
          } catch (exception: Exception) {
            if (updateType == AppUpdateType.IMMEDIATE) {
              preferences.edit().remove("immediateUpdateStarted").apply()
            }
            if (pendingPromise.compareAndSet(promise, null)) {
              promise.reject(CodedException(exception))
            }
          }
        }
        .addOnFailureListener { exception ->
          if (pendingPromise.compareAndSet(promise, null)) {
            promise.reject(CodedException(exception))
          }
        }
    }
  }

  private companion object {
    const val UPDATE_REQUEST_CODE = 17_362
  }
}
