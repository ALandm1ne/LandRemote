package landremote

import org.json.JSONArray
import org.junit.Assert.*
import org.junit.Test
import java.io.File
import kotlin.math.roundToInt

class ViewportGeometryTest {
    private fun JSONArray.rect() = PixelRect(getInt(0), getInt(1), getInt(2), getInt(3))

    @Test fun allSharedFixtures() {
        // Gradle supplies an absolute path. Fall back to the app module's Java source root.
        val fixture = System.getProperty("viewportGolden")?.let { File(it) }
            ?: File("src/test/java", "../../../../../../testdata/viewport-geometry-golden.json")
        assertEquals("viewport-geometry-golden.json", fixture.name)
        val cases = JSONArray(fixture.readText(Charsets.UTF_8))
        assertTrue(cases.length() > 0)
        for (i in 0 until cases.length()) {
            val case = cases.getJSONObject(i)
            val holes = case.optJSONArray("holes") ?: JSONArray()
            val viewport = ViewportGeometry(
                source = case.getJSONArray("source").rect(),
                visible = case.getJSONArray("visible").rect(),
                dest = case.getJSONArray("dest").rect(),
                revision = case.getString("revision").toULong(),
                holes = List(holes.length()) { holes.getJSONArray(it).rect() },
            )
            val samples = case.getJSONArray("samples")
            assertTrue(samples.length() > 0)
            for (j in 0 until samples.length()) {
                val sample = samples.getJSONObject(j)
                val p = sample.getJSONArray("point")
                val mapped = viewport.map(
                    p.getDouble(0), p.getDouble(1), sample.getString("revision").toULong(),
                )
                assertTrue(sample.has("expected"))
                val expected = if (sample.isNull("expected")) null else {
                    val e = sample.getJSONArray("expected")
                    PixelPoint(e.getInt(0), e.getInt(1))
                }
                assertEquals(case.getString("name") + " sample " + j, expected, mapped)
            }
        }
    }

    @Test fun inwardFitAndGestureInsetsPreserveHoles() {
        val safe = SafeInsets(left = 20, top = 10, right = 20, bottom = 10)
            .union(SafeInsets(left = 8, bottom = 10))
        val holes = mutableListOf(PixelRect(40, 90, 80, 48))
        val view = checkNotNull(ViewportGeometry.fit(
            PixelRect(0, 0, 1920, 1080), 1000, 701, ULong.MAX_VALUE, safe, holes,
        ))
        assertEquals(PixelRect(20, 80, 960, 540), view.dest)
        holes.clear()
        assertNull(view.map(40.0, 90.0, ULong.MAX_VALUE))
        assertNull(view.map(39.999, 90.0, ULong.MAX_VALUE - 1uL))
        assertEquals(PixelPoint(0, 0), view.map(20.0, 80.0, ULong.MAX_VALUE))
        assertNull(ViewportGeometry.fit(view.visible, 40, 50, 1uL, safe))
        assertNull(ViewportGeometry.fit(view.visible, 1024, 768, 0uL))
    }

    @Test fun malformedOrNonfiniteNeverMaps() {
        val top = Int.MAX_VALUE
        val p = top.toDouble()
        val rect = PixelRect(top - 1, top - 1, 2, 2)
        val view = ViewportGeometry(rect, rect, rect, 1uL)
        assertEquals(PixelPoint(top, top), view.map(p + 0.5, p + 0.5, 1uL))
        for (bad in listOf(Double.NaN, Double.POSITIVE_INFINITY, Double.NEGATIVE_INFINITY, p + 1)) {
            assertNull(view.map(bad, p, 1uL))
            assertNull(view.map(p, bad, 1uL))
        }
        val invalid = listOf(
            ViewportGeometry(rect, rect, rect.copy(width = 3), 1uL),
            ViewportGeometry(rect, rect.copy(width = 1), rect, 1uL),
            ViewportGeometry(rect, rect, rect, 1uL, listOf(rect.copy(height = 0))),
            ViewportGeometry(rect.copy(x = -1), rect, rect, 1uL),
        )
        for (geometry in invalid) assertNull(geometry.map(p, p, 1uL))
    }

    @Test fun encodedLetterboxAndImeInsetsAreExcluded() {
        val layout = checkNotNull(ViewportGeometry.fit(PixelRect(2, 2, 200, 100), 400, 400, 3uL,
            SafeInsets(top = 50, bottom = 150)))
        val video = checkNotNull(layout.video(PixelRect(20, 10, 160, 80)))
        assertNull(video.map(39.99, 70.0, 3uL))
        assertNull(video.map(40.0, 230.0, 3uL))
        assertEquals(PixelPoint(20, 10), video.map(40.0, 70.0, 3uL))
        assertEquals(PixelPoint(359, 229), video.overlay(PixelPoint(179, 89)))
        assertNull(video.map(40.0, 70.0, 2uL))
    }

    @Test fun fourCornersUseTheActualSurfaceEvenWhenScrolledBeyondBothEdges() {
        val frame = PixelRect(0, 0, 1600, 1000)
        val base = checkNotNull(ViewportGeometry.fit(frame, 420, 280, 1uL, SafeInsets(10, 15, 10, 15)))
        for (scale in listOf(1.0, 1.125, 2.0, 3.25, 4.0, 10.0)) {
            for (dx in listOf(-9999.0, 0.0, 9999.0)) for (dy in listOf(-9999.0, 0.0, 9999.0)) {
                val view = checkNotNull(base.transform(scale, 210.0, 140.0, 210 + dx, 140 + dy, 2uL))
                val s = view.surfaceRect
                val d = view.dest
                assertEquals(minOf(scale, 4.0).toFloat(), view.zoom, 0f)
                assertEquals(base.dest, d)
                assertTrue(s.x <= d.x && s.y <= d.y && s.right >= d.right && s.bottom >= d.bottom)
                assertEquals(PixelRect(d.x - s.x, d.y - s.y, 400, 250), view.localClip)
                for (x in listOf(10, 409)) for (y in listOf(15, 264)) {
                    val point = PixelPoint(
                        ((x - s.x) * 1599.0 / (s.width - 1)).roundToInt(),
                        ((y - s.y) * 999.0 / (s.height - 1)).roundToInt(),
                    )
                    assertEquals(point, view.map(x.toDouble(), y.toDouble(), 2uL))
                    assertEquals(PixelPoint(x, y), view.overlay(point))
                }
                assertNull(view.map(9.99, 25.0, 2uL))
                assertNull(view.map(409.0, 265.0, 2uL))
                assertNull(view.map(409.0, 264.0, 1uL))
                assertEquals(view.map(409.0, 264.0, 2uL), view.map(409.99, 264.99, 2uL))
            }
        }
    }

    @Test fun encodedLetterboxIsExcludedAfterZoomAndPan() {
        val base = checkNotNull(ViewportGeometry.fit(PixelRect(2, 2, 200, 100), 400, 400, 7uL))
        val content = PixelRect(20, 10, 160, 80)
        val zoomed = checkNotNull(base.transform(2.0, 199.5, 199.5, 199.5, 199.5, 8uL, content))
        assertEquals(PixelRect(-200, 0, 800, 400), zoomed.surfaceRect)
        assertEquals(PixelRect(200, 0, 400, 400), zoomed.localClip)
        val view = checkNotNull(zoomed.video(content))
        assertEquals(PixelRect(0, 40, 400, 320), view.dest)
        assertNull(view.map(0.0, 39.99, 8uL))
        assertNull(view.map(12.0, 360.0, 8uL))
        assertNull(view.overlay(PixelPoint(20, 10)))
        assertEquals(PixelPoint(50, 10), view.map(0.0, 40.0, 8uL))
        assertEquals(PixelPoint(149, 89), view.map(399.0, 359.0, 8uL))
        val left = checkNotNull(view.transform(1.0, 0.0, 0.0, 900.0, 900.0, 9uL))
        val right = checkNotNull(left.transform(1.0, 0.0, 0.0, -900.0, -900.0, 10uL))
        assertEquals(PixelPoint(20, 10), left.map(0.0, 40.0, 9uL))
        assertEquals(PixelPoint(179, 89), right.map(399.0, 359.0, 10uL))
        val reset = checkNotNull(right.reset(11uL))
        assertEquals(1f, reset.zoom, 0f)
        assertEquals(base.video(content)?.dest, reset.dest)
        assertEquals(base.surfaceRect, reset.surfaceRect)
    }

    @Test fun invalidTransformCannotReuseRevisionOrLoseExclusions() {
        val base = checkNotNull(ViewportGeometry.fit(PixelRect(0, 0, 400, 300), 400, 300, 1uL,
            holes = listOf(PixelRect(10, 10, 20, 30))))
        for (bad in listOf(0.0, -1.0, Double.NaN, Double.POSITIVE_INFINITY)) {
            assertNull(base.transform(bad, 120.0, 140.0, 130.0, 150.0, 2uL))
        }
        assertNull(base.transform(2.0, Double.NaN, 140.0, 130.0, 150.0, 2uL))
        assertNull(base.transform(2.0, 120.0, 140.0, 130.0, 150.0, 1uL))
        assertNull(base.reset(0uL))
        val zoom = checkNotNull(base.transform(2.0, 120.0, 140.0, 130.0, 150.0, 2uL))
        assertNull(zoom.map(11.0, 12.0, 2uL))
        assertEquals(base.map(120.0, 140.0, 1uL), zoom.map(130.0, 150.0, 2uL))
        var panned = zoom
        repeat(8) {
            panned = checkNotNull(panned.transform(1.0, 120.0, 140.0, 120.25, 139.75, panned.revision + 1uL))
        }
        assertEquals(zoom.surfaceRect.x + 2, panned.surfaceRect.x)
        assertEquals(zoom.surfaceRect.y - 2, panned.surfaceRect.y)
        val out = checkNotNull(zoom.transform(0.1, 200.0, 250.0, 10.0, 15.0, 3uL))
        assertEquals(base.dest, out.dest)
        assertEquals(1f, out.zoom, 0f)
    }
}
