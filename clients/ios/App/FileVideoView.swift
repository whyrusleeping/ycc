import AVKit
import Combine
import SwiftUI
import YccKit

/// AVKit handles controls and seeking directly against the signed media endpoint.
struct FileVideoView: View {
    let url: URL?
    let mediaType: String
    let size: Int64

    @Environment(\.scenePhase) private var scenePhase
    @State private var player: AVPlayer?
    @State private var failed = false

    var body: some View {
        Group {
            if url == nil || failed {
                ContentUnavailableView(
                    "Can’t play video", systemImage: "film",
                    description: Text("\(mediaType) · \(FileViewerModel.formattedSize(size))\nReopen the file to try again."))
            } else if let player, let item = player.currentItem {
                VideoPlayer(player: player)
                    .onReceive(item.publisher(for: \.status).receive(on: DispatchQueue.main)) { status in
                        if status == .failed { playbackFailed() }
                    }
                    .onReceive(NotificationCenter.default.publisher(for: AVPlayerItem.failedToPlayToEndTimeNotification, object: item)
                        .receive(on: DispatchQueue.main)) { _ in
                        playbackFailed()
                    }
            } else {
                ProgressView()
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .onAppear {
            failed = false
            if let url { player = AVPlayer(url: url) }
        }
        .onChange(of: scenePhase) { _, phase in
            if phase == .background { player?.pause() }
        }
        .onDisappear { stop() }
    }

    private func playbackFailed() {
        failed = true
        stop()
    }

    private func stop() {
        player?.pause()
        player?.replaceCurrentItem(with: nil)
        player = nil
    }
}
