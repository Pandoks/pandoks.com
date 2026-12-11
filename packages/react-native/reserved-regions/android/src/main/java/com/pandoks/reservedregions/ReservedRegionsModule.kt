package com.pandoks.reservedregions

import android.app.Activity
import android.content.Context
import android.graphics.Rect
import android.os.Looper
import android.view.WindowInsets
import androidx.core.view.ViewCompat
import androidx.window.WindowSdkExtensions
import androidx.window.layout.FoldingFeature
import androidx.window.layout.WindowInfoTracker
import expo.modules.kotlin.AppContext
import expo.modules.kotlin.modules.Module
import expo.modules.kotlin.modules.ModuleDefinition
import expo.modules.kotlin.viewevent.EventDispatcher
import expo.modules.kotlin.views.ExpoView
import kotlinx.coroutines.Job
import kotlinx.coroutines.launch

class ReservedRegionsModule : Module() {
  override fun definition() = ModuleDefinition {
    Name("ReservedRegions")

    OnCreate { refreshRegions() }
    OnActivityEntersForeground { refreshRegions() }

    Function("getRegions") {
      val activity = appContext.currentActivity ?: return@Function emptyList<Map<String, Any>>()
      if (Looper.myLooper() == Looper.getMainLooper()) {
        reservedRegions(activity).also { latestRegions = it }
      } else {
        latestRegions
      }
    }

    View(ReservedRegionsView::class) {
      Events("onRegionsChange")
    }
  }

  private fun refreshRegions() {
    appContext.mainQueue.launch {
      appContext.currentActivity?.let { latestRegions = reservedRegions(it) }
    }
  }
}

class ReservedRegionsView(context: Context, appContext: AppContext) : ExpoView(context, appContext) {
  private val onRegionsChange by EventDispatcher()
  private var regions: List<Map<String, Any>>? = null
  private var layoutInfoJob: Job? = null

  override fun onAttachedToWindow() {
    super.onAttachedToWindow()
    val activity = appContext.currentActivity ?: return
    layoutInfoJob?.cancel()
    layoutInfoJob = appContext.mainQueue.launch {
      WindowInfoTracker.getOrCreate(activity).windowLayoutInfo(activity).collect { layoutInfo ->
        collectedFolds = layoutInfo.displayFeatures.filterIsInstance<FoldingFeature>()
        emitIfChanged()
      }
    }
    emitIfChanged()
  }

  override fun onDetachedFromWindow() {
    layoutInfoJob?.cancel()
    layoutInfoJob = null
    super.onDetachedFromWindow()
  }

  // NOTE: skips LinearLayout's child layout, since React Native positions the children
  override fun onLayout(changed: Boolean, left: Int, top: Int, right: Int, bottom: Int) = emitIfChanged()

  // NOTE: a 180° rotation moves the cutouts without resizing the window or changing the folds
  override fun onApplyWindowInsets(insets: WindowInsets): WindowInsets {
    emitIfChanged()
    return super.onApplyWindowInsets(insets)
  }

  private fun emitIfChanged() {
    val activity = appContext.currentActivity ?: return
    val current = reservedRegions(activity)
    latestRegions = current
    if (current != regions) {
      regions = current
      onRegionsChange(mapOf("regions" to current))
    }
  }
}

// NOTE: older window extensions have no synchronous read, so they reuse the folds the view last collected
private var collectedFolds = emptyList<FoldingFeature>()
// NOTE: getRegions runs on the JS thread, so UI-thread callbacks publish an atomic snapshot for it
@Volatile private var latestRegions: List<Map<String, Any>> = emptyList()

private fun reservedRegions(activity: Activity): List<Map<String, Any>> {
  val folds = if (WindowSdkExtensions.getInstance().extensionVersion >= 9) {
    WindowInfoTracker.getOrCreate(activity)
      .getCurrentWindowLayoutInfo(activity)
      .displayFeatures
      .filterIsInstance<FoldingFeature>()
  } else {
    collectedFolds
  }
  val density = activity.resources.displayMetrics.density
  fun record(kind: String, bounds: Rect, active: Boolean) = mapOf(
    "kind" to kind,
    "frame" to mapOf(
      "x" to bounds.left / density,
      "y" to bounds.top / density,
      "width" to bounds.width() / density,
      "height" to bounds.height() / density
    ),
    "active" to active
  )
  val cutouts = activity.window?.decorView?.let(ViewCompat::getRootWindowInsets)?.displayCutout?.boundingRects.orEmpty()
  return folds.map { record("division", it.bounds, it.isSeparating) } + cutouts.map { record("occlusion", it, true) }
}
