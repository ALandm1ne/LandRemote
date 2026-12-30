package landremote

import java.util.Base64
import org.junit.Assert.*
import org.junit.Test

class DeviceHomeTest {
    private val peers = (1..9).map { n ->
        PeerRecord(n.toString().repeat(64), Base64.getEncoder().encodeToString(ByteArray(32)),
            "host", 123L, revoked = n == 9)
    }
    private val directory = PeerDirectory("0".repeat(64), peers, mapOf(peers[7].deviceId to "123456"))

    @Test fun groupsOnlyConfirmedHostsAndKeepsDirectoryOrder() {
        val states = listOf("offline", "ready", "restricted", "busy", "online", "unknown")
        val statuses = peers.mapIndexedNotNull { i, peer ->
            if (i == 6) null else PeerStatus(peer.deviceId, states.getOrElse(i) { "ready" })
        }.reversed().associateBy { it.peerId }
        val (online, other) = directory.deviceGroups(statuses)
        assertEquals("在线设备", online.title)
        assertEquals(peers.subList(1, 5), online.peers)
        assertEquals("离线 / 未知设备", other.title)
        assertEquals(listOf(peers[0], peers[5], peers[6]), other.peers)
        assertEquals(peers.take(7), directory.confirmedHosts())
    }

    @Test fun unavailableSignalPreservesAllPairedCardsAndTrustBoundaries() {
        val (online, other) = directory.deviceGroups(emptyMap())
        assertTrue(online.peers.isEmpty())
        assertEquals(peers.take(7), other.peers)
        assertTrue(directory.copy(peers = peers.takeLast(2)).deviceGroups(emptyMap()).isEmpty())
    }

    @Test fun limitedDesktopOffersOnlyWatchAndMissingStatusDoesNotBlockLan() {
        val peer = peers.first().deviceId
        val restricted = PeerStatus(peer, "restricted", "login-screen")
        val watchOnly = PeerStatus(peer, "ready", "ordinary-desktop", "read-only")
        for (status in listOf(restricted, watchOnly)) {
            assertFalse(status.allows(SessionMode.CONTROL_DESKTOP))
            assertTrue(status.allows(SessionMode.READ_ONLY))
        }
        for (mode in listOf(SessionMode.CONTROL_DESKTOP, SessionMode.READ_ONLY)) {
            assertFalse(PeerStatus(peer, "busy").allows(mode))
            assertTrue(PeerStatus(peer, "offline").allows(mode))
            assertTrue(PeerStatus(peer, "unknown").allows(mode))
            assertTrue(null.allows(mode))
        }
    }

    @Test fun mergePeerStatusesPreservesFreshStateAcrossTransientUnknownUntilLeaseExpires() {
        val peer = peers.first().deviceId
        val ready = PeerStatus(peer, "ready", "ordinary-desktop", "desktop", updatedAt = 100L)
        val first = mergePeerStatuses(emptyMap(), listOf(ready), nowMs = 1_000L, nowEpochSec = 100L)
        assertEquals("ready", first[peer]?.status?.state)

        // A transient timeout ("unknown") within the 30s lease keeps the fresh ready status.
        val unknown = PeerStatus(peer, "unknown")
        val kept = mergePeerStatuses(first, listOf(unknown), nowMs = 16_000L, nowEpochSec = 115L)
        assertEquals("ready", kept[peer]?.status?.state)
        assertEquals(1_000L, kept[peer]?.observedAtMs)

        // An explicit offline observation overrides immediately.
        val offline = PeerStatus(peer, "offline")
        val wentOffline = mergePeerStatuses(kept, listOf(offline), nowMs = 17_000L, nowEpochSec = 116L)
        assertEquals("offline", wentOffline[peer]?.status?.state)

        // Once the 30s lease elapses, unknown replaces the expired status.
        val expired = mergePeerStatuses(kept, listOf(unknown), nowMs = 31_000L, nowEpochSec = 130L)
        assertEquals("unknown", expired[peer]?.status?.state)
        assertTrue(prunePeerStatuses(kept, nowMs = 31_000L).isEmpty())
    }

    @Test fun presenceAloneCannotDowngradeOrRenewFreshSignedStates() {
        val peer = peers.first().deviceId
        val online = PeerStatus(peer, "online")
        val offline = PeerStatus(peer, "offline")
        for (state in listOf("ready", "busy", "restricted")) {
            val signed = PeerStatus(peer, state, updatedAt = 100L)
            val first = mergePeerStatuses(emptyMap(), listOf(signed), 1_000L, 110L)
            val kept = mergePeerStatuses(first, listOf(online), 16_000L, 125L)
            assertEquals(first, kept)
            val expired = mergePeerStatuses(kept, listOf(online), 21_000L, 130L)
            assertEquals(online, expired[peer]?.status)
            for (replacement in listOf(offline, online.copy(updatedAt = 126L), PeerStatus(peer, "busy", updatedAt = 126L))) {
                val next = mergePeerStatuses(kept, listOf(replacement), 17_000L, 126L)
                assertEquals(replacement, next[peer]?.status)
                assertEquals(47_000L, next[peer]?.expiresAtMs)
            }
        }
    }

    @Test fun signedAgeLimitsMonotonicExpiryAndClockSkewCannotExtendIt() {
        val peer = peers.first().deviceId
        fun observation(updated: Long, now: Long) = mergePeerStatuses(
            emptyMap(), listOf(PeerStatus(peer, "busy", updatedAt = updated)),
            nowMs = 10_000L, nowEpochSec = now, millisOfSecond = 750L,
        )
        val nearExpiry = observation(100L, 129L)
        assertFalse(prunePeerStatuses(nearExpiry, 10_249L)[peer]?.status.allows(SessionMode.READ_ONLY))
        assertTrue(prunePeerStatuses(nearExpiry, 10_250L).isEmpty())
        assertTrue(prunePeerStatuses(nearExpiry, 9_999L).isEmpty())
        assertTrue(observation(100L, 130L).isEmpty())
        assertTrue(observation(1L, Long.MAX_VALUE).isEmpty())
        assertEquals(40_000L, observation(Long.MAX_VALUE, 100L)[peer]?.expiresAtMs)
        assertEquals(40_000L, observation(100L, Long.MIN_VALUE)[peer]?.expiresAtMs)
        assertEquals(40_000L, observation(0L, 100L)[peer]?.expiresAtMs)
    }

    @Test fun probeBackoffStartsImmediatelyAndCapsAtNormalPollingInterval() {
        assertEquals(listOf(0L, 1_500L, 5_000L, 15_000L, 15_000L), (0..4).map(::probeBackoffMs))
    }
}
