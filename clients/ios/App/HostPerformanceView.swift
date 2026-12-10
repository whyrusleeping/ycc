import Charts
import SwiftUI
import YccKit
import YccProto

struct HostPerformanceView: View {
    @Environment(AppModel.self) private var app
    @Environment(\.scenePhase) private var phase
    @State private var history: Ycc_V1_GetHostPerformanceResponse?
    @State private var loadError: String?

    var body: some View {
        List {
            if let loadError {
                ContentUnavailableView("Couldn’t load host performance", systemImage: "waveform.path.ecg",
                                       description: Text(loadError))
            }
            if let history {
                if let latest = history.samples.last {
                    Section {
                        Text("The daemon samples its host every 10 seconds. Charts show up to an hour of history. Gaps mean no reading.")
                        if latest.hasTimestamp {
                            LabeledContent("Latest sample", value: latest.timestamp.date.formatted(date: .abbreviated, time: .standard))
                        }
                    }
                    ForEach([HostMetric.cpu, .used, .gpu], id: \.self) { metric in
                        metricSection(metric, samples: history.samples, latest: latest)
                    }
                } else {
                    ContentUnavailableView("No samples yet", systemImage: "waveform.path.ecg",
                                           description: Text("Waiting for the daemon’s next reading."))
                }
            } else if loadError == nil {
                ProgressView("Loading host performance…")
            }
        }
        .navigationTitle("Host performance")
        .task(id: phase == .active ? app.client.map(ObjectIdentifier.init) : nil) {
            guard phase == .active, let client = app.client else { return }
            history = nil
            loadError = nil
            while !Task.isCancelled {
                do {
                    let snapshot = try await client.getHostPerformance()
                    guard !Task.isCancelled, app.client === client else { return }
                    history = snapshot
                    loadError = nil
                } catch {
                    guard !Task.isCancelled, app.client === client else { return }
                    if error as? YccError == .unauthorized {
                        app.handleUnauthorized()
                        return
                    }
                    loadError = (error as? YccError)?.displayMessage ?? error.localizedDescription
                }
                do { try await Task.sleep(for: .seconds(10)) } catch { return }
            }
        }
    }

    private func metricSection(_ metric: HostMetric, samples: [Ycc_V1_HostPerformanceSample],
                               latest: Ycc_V1_HostPerformanceSample) -> some View {
        let runs = metric.runs(in: samples)
        let memoryScale = samples.compactMap(HostMetric.total.value).max() ?? 0
        let upper = metric.isMemory ? max(1, memoryScale, runs.flatMap { $0 }.map(\.value).max() ?? 0) : 100
        return Section(metric.rawValue) {
            let reading = metric.currentText(latest)
            LabeledContent(loadError != nil ? "Last reading" : metric == .gpu ? "Reporting GPU average" : "Current",
                           value: metric == .used && latest.hasMemoryTotalBytes ? "\(reading) of \(HostMetric.total.currentText(latest))" : reading)
                .monospacedDigit()
            if let first = samples.first(where: { $0.hasTimestamp }),
               let last = samples.last(where: { $0.hasTimestamp }), !runs.isEmpty {
                let end = last.timestamp.date
                let start = min(first.timestamp.date, end.addingTimeInterval(-10))
                Chart {
                    ForEach(runs.indices, id: \.self) { i in
                        ForEach(runs[i]) { point in
                            if runs[i].count == 1 {
                                PointMark(x: .value("Time", point.time), y: .value(metric.unit, point.value))
                            } else {
                                LineMark(x: .value("Time", point.time), y: .value(metric.unit, point.value),
                                         series: .value("Run", i))
                            }
                        }
                    }
                }
                .chartXScale(domain: start...end)
                .chartYScale(domain: 0...upper)
                .chartYAxisLabel(metric.unit)
                .frame(height: 110)
                .accessibilityLabel("Recent \(metric.rawValue.lowercased())")
            } else {
                Text("No recent readings").foregroundStyle(.secondary)
            }
        }
    }
}

enum HostMetric: String, CaseIterable {
    case cpu = "CPU utilization", gpu = "GPU utilization", used = "Memory used", total = "Total memory"

    var isMemory: Bool { self == .used || self == .total }
    var unit: String { isMemory ? "GB" : "%" }

    func value(_ s: Ycc_V1_HostPerformanceSample) -> Double? {
        switch self {
        case .cpu: return s.hasCpuPercent && (0...100).contains(s.cpuPercent) ? s.cpuPercent : nil
        case .gpu: return s.hasGpuPercent && (0...100).contains(s.gpuPercent) ? s.gpuPercent : nil
        case .used: return s.hasMemoryUsedBytes ? Double(s.memoryUsedBytes) / 1e9 : nil
        case .total: return s.hasMemoryTotalBytes ? Double(s.memoryTotalBytes) / 1e9 : nil
        }
    }

    func currentText(_ sample: Ycc_V1_HostPerformanceSample) -> String {
        guard let value = value(sample) else { return "Unavailable" }
        if isMemory {
            let bytes = self == .used ? sample.memoryUsedBytes : sample.memoryTotalBytes
            if let bytes = Int64(exactly: bytes) { return bytes.formatted(.byteCount(style: .decimal)) }
        }
        return value.formatted(.number.precision(.fractionLength(0...1))) + (isMemory ? " GB" : "%")
    }

    struct Point: Identifiable {
        let id: Int
        let time: Date
        let value: Double
    }

    /// A missing field breaks just its own trace. A missed 10-second tick breaks every trace;
    /// allow the same five seconds of sampling jitter as the web history.
    func runs(in samples: [Ycc_V1_HostPerformanceSample]) -> [[Point]] {
        var runs: [[Point]] = []
        var previous: Date?
        for (i, sample) in samples.enumerated() {
            guard sample.hasTimestamp, let value = value(sample) else {
                previous = nil
                continue
            }
            let time = sample.timestamp.date
            if previous.map({ time.timeIntervalSince($0) > 15 }) ?? true { runs.append([]) }
            runs[runs.count - 1].append(Point(id: i, time: time, value: value))
            previous = time
        }
        return runs
    }
}
