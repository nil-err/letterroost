import Foundation

public enum MailDateFormatting: Sendable {
    private static let zhLocale = Locale(identifier: "zh_CN")

    /// Unified smart list date format:
    /// - Today: `HH:mm`
    /// - Yesterday: `昨天`
    /// - 2..6 days ago: short Chinese weekday (`周三`)
    /// - Earlier same year: `M月d日`
    /// - Different year: `yyyy/M/d`
    public static func listDate(_ date: Date, now: Date = Date(), calendar: Calendar = .current) -> String {
        if calendar.isDate(date, inSameDayAs: now) {
            let comps = calendar.dateComponents([.hour, .minute], from: date)
            return String(format: "%02d:%02d", comps.hour ?? 0, comps.minute ?? 0)
        }
        if let yesterday = calendar.date(byAdding: .day, value: -1, to: now),
           calendar.isDate(date, inSameDayAs: yesterday) {
            return "昨天"
        }
        let startOfToday = calendar.startOfDay(for: now)
        let startOfDate = calendar.startOfDay(for: date)
        if let days = calendar.dateComponents([.day], from: startOfDate, to: startOfToday).day,
           (2...6).contains(days) {
            let weekday = calendar.component(.weekday, from: date) // 1 = Sun ... 7 = Sat
            let names = ["", "周日", "周一", "周二", "周三", "周四", "周五", "周六"]
            if weekday >= 1 && weekday < names.count {
                return names[weekday]
            }
        }
        let nowYear = calendar.component(.year, from: now)
        let dateYear = calendar.component(.year, from: date)
        let month = calendar.component(.month, from: date)
        let day = calendar.component(.day, from: date)
        if nowYear == dateYear {
            return "\(month)月\(day)日"
        }
        return "\(dateYear)/\(month)/\(day)"
    }

    public static func fullDateTime(_ date: Date, calendar: Calendar = .current) -> String {
        let c = calendar.dateComponents([.year, .month, .day, .hour, .minute], from: date)
        return String(
            format: "%04d/%02d/%02d %02d:%02d",
            c.year ?? 0, c.month ?? 0, c.day ?? 0, c.hour ?? 0, c.minute ?? 0
        )
    }

    public static func shortMonthDay(_ date: Date, calendar: Calendar = .current) -> String {
        let c = calendar.dateComponents([.month, .day], from: date)
        return String(format: "%02d/%02d", c.month ?? 0, c.day ?? 0)
    }

    public static func syncStatusText(lastRefreshedAt: Date?, isRefreshing: Bool, now: Date = Date(), calendar: Calendar = .current) -> String {
        if isRefreshing {
            return "正在刷新…"
        }
        guard let lastRefreshedAt else {
            return "就绪"
        }
        if now.timeIntervalSince(lastRefreshedAt) < 60 {
            return "刚刚更新"
        }
        let c = calendar.dateComponents([.hour, .minute], from: lastRefreshedAt)
        return String(format: "更新于 %02d:%02d", c.hour ?? 0, c.minute ?? 0)
    }

    public static func countdownMMSS(seconds: Int) -> String {
        let clamped = max(0, seconds)
        return String(format: "%02d:%02d", clamped / 60, clamped % 60)
    }
}
