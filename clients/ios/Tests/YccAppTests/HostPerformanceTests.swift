import XCTest
import YccProto
@testable import Ycc

final class HostPerformanceTests: XCTestCase {
    func testTraceBreaksOnAbsentReadingsMissingTimestampsAndMissedTicks() {
        func sample(_ second: Int64?, _ cpu: Double?) -> Ycc_V1_HostPerformanceSample {
            var sample = Ycc_V1_HostPerformanceSample()
            if let second { sample.timestamp.seconds = second }
            if let cpu { sample.cpuPercent = cpu }
            return sample
        }
        let samples = [sample(0, 0), sample(11, 50), sample(20, nil), sample(30, 60),
                       sample(nil, 70), sample(40, 80), sample(60, 90)]
        XCTAssertEqual(HostMetric.cpu.runs(in: samples).map { $0.map(\.value) }, [[0, 50], [60], [80], [90]])
        XCTAssertTrue(HostMetric.gpu.runs(in: samples).isEmpty)
        XCTAssertEqual(HostMetric.cpu.currentText(samples[2]), "Unavailable")
    }

    func testMemoryFieldsHaveIndependentPresence() {
        var sample = Ycc_V1_HostPerformanceSample()
        sample.memoryUsedBytes = 0
        XCTAssertEqual(HostMetric.used.value(sample), 0)
        XCTAssertNil(HostMetric.total.value(sample))
        sample.clearMemoryUsedBytes()
        sample.memoryTotalBytes = 8_000_000_000
        XCTAssertNil(HostMetric.used.value(sample))
        XCTAssertEqual(HostMetric.total.value(sample), 8)
    }
}
