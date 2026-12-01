import Foundation

/// The hardware keyboard's highlighted task in the backlog
/// (docs/design/ios-client.md, "Hardware keyboard"): a board lane and the
/// task in it, if the lane has any. The list uses the task alone.
public struct BacklogKeyCursor: Equatable, Sendable {
    public var lane: TaskStatus
    public var task: String?

    public init(lane: TaskStatus = .todo, task: String? = nil) {
        self.lane = lane
        self.task = task
    }

    /// The same cursor on a fresh board: on its task's lane now (a moved card
    /// takes the cursor with it), else on the first task of its lane.
    public func settled(in lanes: [BacklogSection]) -> BacklogKeyCursor {
        if let task, let lane = lanes.first(where: { $0.tasks.contains { $0.id == task } }) {
            return BacklogKeyCursor(lane: lane.status, task: task)
        }
        let lane = lanes.first { $0.status == lane } ?? lanes.first
        return BacklogKeyCursor(lane: lane?.status ?? self.lane, task: lane?.tasks.first?.id)
    }

    /// `step` cards down (up when negative) its lane, stopping at the ends.
    public func movingRows(_ step: Int, in lanes: [BacklogSection]) -> BacklogKeyCursor {
        let current = settled(in: lanes)
        guard let lane = lanes.first(where: { $0.status == current.lane }) else { return current }
        return BacklogKeyCursor(lane: lane.status, task: Self.step(current.task, by: step, in: lane.tasks.map(\.id)))
    }

    /// `step` lanes right (left when negative), stopping at the ends, onto
    /// the card at the same row there (its last when the lane is shorter).
    public func movingLanes(_ step: Int, in lanes: [BacklogSection]) -> BacklogKeyCursor {
        let current = settled(in: lanes)
        guard let index = lanes.firstIndex(where: { $0.status == current.lane }) else { return current }
        let row = current.task.flatMap { task in lanes[index].tasks.firstIndex { $0.id == task } } ?? 0
        let target = lanes[min(max(index + step, 0), lanes.count - 1)]
        let task = target.tasks.isEmpty ? nil : target.tasks[min(row, target.tasks.count - 1)].id
        return BacklogKeyCursor(lane: target.status, task: task)
    }

    /// The id `step` rows from `current` in `ids`, stopping at the ends; the
    /// first (or last, going up) when `current` is not among them.
    public static func step(_ current: String?, by step: Int, in ids: [String]) -> String? {
        guard !ids.isEmpty else { return nil }
        guard let current, let index = ids.firstIndex(of: current) else {
            return step >= 0 ? ids.first : ids.last
        }
        return ids[min(max(index + step, 0), ids.count - 1)]
    }
}
