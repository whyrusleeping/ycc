import SwiftUI
import YccKit

// The subscription allowance at a glance: a compact meter in the workspace
// drawer's header (always, while the daemon has subscription accounts) and a
// pill atop the home list only while it needs a look. Both open Usage, which
// has the per-account, per-window detail.

extension SubscriptionAllowanceSummary.Level {
    /// Neutral while normal: the meter must not draw the eye then.
    var tint: Color {
        switch self {
        case .normal: return Color.secondary
        case .warning: return Theme.attention
        case .critical: return Theme.danger
        }
    }
}

/// The drawer header's meter: "Allowance" with a thin bar of the fullest
/// window and its percentage, plus a cue when an account needs a login.
struct AllowanceMeter: View {
    let summary: SubscriptionAllowanceSummary
    let action: () -> Void

    var body: some View {
        Button(action: action) {
            HStack(spacing: 8) {
                Image(systemName: summary.needsLogin.isEmpty ? "gauge.with.dots.needle.33percent" : "person.crop.circle.badge.exclamationmark")
                    .font(.caption2)
                    .foregroundStyle(summary.needsLogin.isEmpty ? Color.secondary : Theme.attention)
                    .frame(width: 14)
                MeterBar(fraction: summary.fraction, tint: barTint)
                    .frame(height: 4)
                Text(summary.percentText)
                    .font(.caption.monospacedDigit())
                    .foregroundStyle(summary.level == .normal ? Color.secondary : summary.level.tint)
                    .fixedSize()
                Image(systemName: "chevron.forward")
                    .font(.system(size: 9, weight: .semibold))
                    .foregroundStyle(Color(.tertiaryLabel))
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel("Subscription allowance")
        .accessibilityValue(summary.accessibilityText)
        .accessibilityHint("Opens Usage")
    }

    /// The bar keeps a quiet accent while normal so it still reads as a gauge.
    private var barTint: Color {
        summary.level == .normal ? Color.accentColor.opacity(0.7) : summary.level.tint
    }
}

/// A subtle warning pill atop the home list: a window at 80% or more, a
/// capped account, or a login to redo. Taps straight into Usage.
struct AllowanceAttentionPill: View {
    let summary: SubscriptionAllowanceSummary
    let action: () -> Void

    var body: some View {
        Button(action: action) {
            HStack(spacing: 6) {
                Image(systemName: summary.needsLogin.isEmpty ? "gauge.with.dots.needle.67percent" : "person.crop.circle.badge.exclamationmark")
                    .font(.caption)
                Text(summary.attentionText)
                    .font(.caption.weight(.medium))
                    .lineLimit(1)
                    .truncationMode(.middle)
                Spacer(minLength: 4)
                Text("Usage")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                Image(systemName: "chevron.forward")
                    .font(.system(size: 9, weight: .semibold))
                    .foregroundStyle(Color(.tertiaryLabel))
            }
            .foregroundStyle(summary.level.tint)
            .padding(.horizontal, 10)
            .padding(.vertical, 6)
            .background(summary.level.tint.opacity(0.1), in: RoundedRectangle(cornerRadius: 6, style: .continuous))
            .contentShape(RoundedRectangle(cornerRadius: 6, style: .continuous))
        }
        .buttonStyle(.plain)
        .accessibilityLabel(summary.attentionText)
        .accessibilityHint("Opens Usage")
    }
}

/// A thin rounded gauge.
private struct MeterBar: View {
    let fraction: Double
    let tint: Color

    var body: some View {
        GeometryReader { geometry in
            ZStack(alignment: .leading) {
                Capsule().fill(Color.primary.opacity(0.1))
                Capsule()
                    .fill(tint)
                    .frame(width: max(fraction > 0 ? 3 : 0, geometry.size.width * min(max(fraction, 0), 1)))
            }
        }
    }
}
