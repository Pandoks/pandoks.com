package com.pandoks.watch

import android.os.Bundle
import com.google.android.gms.wearable.CapabilityClient
import com.google.android.gms.wearable.DataClient
import com.google.android.gms.wearable.DataEvent
import com.google.android.gms.wearable.DataMap
import com.google.android.gms.wearable.DataMapItem
import com.google.android.gms.wearable.PutDataMapRequest
import com.google.android.gms.wearable.Wearable
import expo.modules.kotlin.Promise
import expo.modules.kotlin.modules.Module
import expo.modules.kotlin.modules.ModuleDefinition
import java.util.concurrent.atomic.AtomicInteger

// NOTE: the Wear OS app declares this capability and uses these paths
private const val WATCH_CAPABILITY = "watch_app"
private const val PHONE_CONTEXT_PATH = "/phone_context"
private const val WATCH_CONTEXT_PATH = "/watch_context"
private const val CONTEXT_KEY = "context"
private const val SENT_AT_KEY = "sentAt"

class WatchModule : Module() {
  @Volatile private var dataClient: DataClient? = null
  @Volatile private var capabilityClient: CapabilityClient? = null
  @Volatile private var isReachable = false
  @Volatile private var receivedApplicationContext = Bundle()
  @Volatile private var hasReceivedChange = false
  private val reachabilityRequest = AtomicInteger()

  private val dataListener = DataClient.OnDataChangedListener { dataEvents ->
    dataEvents
      .filter { dataEvent -> dataEvent.type == DataEvent.TYPE_CHANGED && dataEvent.dataItem.uri.path == WATCH_CONTEXT_PATH }
      .forEach { dataEvent ->
        hasReceivedChange = true
        receive(DataMapItem.fromDataItem(dataEvent.dataItem).dataMap)
      }
  }
  private val capabilityListener = CapabilityClient.OnCapabilityChangedListener { updateReachability() }

  override fun definition() = ModuleDefinition {
    Name("Watch")

    Events("onApplicationContext", "onReachabilityChange")

    Constant("isSupported") { true }

    Property("isReachable") { isReachable }

    Property("receivedApplicationContext") { receivedApplicationContext }

    // NOTE: read the current state only once each listener registers, so no change slips between them
    OnCreate {
      val context = appContext.reactContext?.applicationContext ?: return@OnCreate
      val wearableCapabilityClient = Wearable.getCapabilityClient(context)
      val wearableDataClient = Wearable.getDataClient(context)
      capabilityClient = wearableCapabilityClient
      dataClient = wearableDataClient

      wearableCapabilityClient
        .addListener(capabilityListener, WATCH_CAPABILITY)
        .addOnCompleteListener { task ->
          if (capabilityClient == null) return@addOnCompleteListener
          if (task.isSuccessful) {
            updateReachability()
          } else {
            isReachable = false
            sendEvent("onReachabilityChange", mapOf("isReachable" to false))
          }
        }

      // NOTE: the watch's data item outlives both apps, so read what it sent while this one wasn't running
      wearableDataClient.addListener(dataListener).onSuccessTask { wearableDataClient.dataItems }.addOnSuccessListener { dataItems ->
        // NOTE: each watch keeps its own item, so take the one sent last, unless a change already arrived
        val newestDataMap = try {
          dataItems
            .filter { dataItem -> dataItem.uri.path == WATCH_CONTEXT_PATH }
            .map { dataItem -> DataMapItem.fromDataItem(dataItem).dataMap }
            .maxByOrNull { dataMap -> dataMap.getLong(SENT_AT_KEY) }
        } finally {
          dataItems.release()
        }
        if (dataClient != null && !hasReceivedChange) newestDataMap?.let(::receive)
      }
    }

    OnDestroy {
      dataClient?.removeListener(dataListener)
      capabilityClient?.removeListener(capabilityListener, WATCH_CAPABILITY)
      dataClient = null
      capabilityClient = null
    }

    AsyncFunction("updateApplicationContext") { applicationContext: Map<String, Any>, promise: Promise ->
      val client = dataClient
      if (client == null) {
        promise.reject("ERR_WATCH_UNAVAILABLE", "Watch module is not active", null)
        return@AsyncFunction
      }
      val request = PutDataMapRequest.create(PHONE_CONTEXT_PATH)
      applicationContext.forEach { (key, value) ->
        when (value) {
          is String -> request.dataMap.putString(key, value)
          is Number -> request.dataMap.putDouble(key, value.toDouble())
          is Boolean -> request.dataMap.putBoolean(key, value)
        }
      }
      // NOTE: settles once Play services stores the item or fails, without blocking Expo's async queue
      client.putDataItem(request.asPutDataRequest().setUrgent()).addOnCompleteListener { task ->
        if (task.isSuccessful) {
          promise.resolve()
        } else {
          val exception = task.exception
          promise.reject("ERR_WATCH_SEND", exception?.localizedMessage ?: "Failed to update watch context", exception)
        }
      }
    }
  }

  private fun receive(dataMap: DataMap) {
    if (dataClient == null) return
    val contextBundle = dataMap.getDataMap(CONTEXT_KEY)?.toBundle() ?: return
    receivedApplicationContext = contextBundle
    sendEvent("onApplicationContext", contextBundle)
  }

  private fun updateReachability() {
    val client = capabilityClient ?: return
    // NOTE: lookups can complete out of order, so apply only the latest
    val request = reachabilityRequest.incrementAndGet()
    client.getCapability(WATCH_CAPABILITY, CapabilityClient.FILTER_REACHABLE).addOnCompleteListener { task ->
      if (capabilityClient == null || request != reachabilityRequest.get()) return@addOnCompleteListener
      val reachable = task.isSuccessful && task.result.nodes.isNotEmpty()
      isReachable = reachable
      sendEvent("onReachabilityChange", mapOf("isReachable" to reachable))
    }
  }
}
