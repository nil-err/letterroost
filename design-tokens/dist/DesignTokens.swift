// Generated from W3C DTCG 2025.10 tokens.json (v1.0.0) for LetterRoost.
// Do not edit by hand. Regenerate via generate-tokens.mjs.
// Swift 6 strict concurrency ready (all namespaces and constants are Sendable).

import SwiftUI

private extension Bundle {
  static var designBundle: Bundle {
    #if SWIFT_PACKAGE
    return .module
    #else
    return .main
    #endif
  }
}

public enum AppearanceMode: String, CaseIterable, Identifiable, Sendable {
  case system, light, dark

  public var id: String { rawValue }

  public var label: String {
    switch self {
    case .system: return "跟随系统"
    case .light:  return "浅色"
    case .dark:   return "深色"
    }
  }

  public var colorScheme: ColorScheme? {
    switch self {
    case .system: return nil
    case .light:  return .light
    case .dark:   return .dark
    }
  }
}

public enum DesignTokens: Sendable {
  public static let version = "1.0.0"
  public static let product = "letterroost"

  // MARK: - 1. Neutral Surfaces, Text & Borders (Light + Soft Charcoal Dark)
  public static let bgCanvas      = Color("bgCanvas", bundle: .designBundle)
  public static let bgSurface     = Color("bgSurface", bundle: .designBundle)
  public static let bgElevated    = Color("bgElevated", bundle: .designBundle)
  public static let bgSubtle      = Color("bgSubtle", bundle: .designBundle)
  public static let bgScrim       = Color("bgScrim", bundle: .designBundle)
  public static let textPrimary   = Color("textPrimary", bundle: .designBundle)
  public static let textSecondary = Color("textSecondary", bundle: .designBundle)
  public static let textTertiary  = Color("textTertiary", bundle: .designBundle)
  public static let textOnFill    = Color("textOnFill", bundle: .designBundle)
  public static let borderSubtle  = Color("borderSubtle", bundle: .designBundle)
  public static let borderStrong  = Color("borderStrong", bundle: .designBundle)
  public static let borderFocus   = Color("borderFocus", bundle: .designBundle)

  // MARK: - 2. Shared Semantic Status Colors
  public static let success        = Color("success", bundle: .designBundle)
  public static let successSoft    = Color("successSoft", bundle: .designBundle)
  public static let warning        = Color("warning", bundle: .designBundle)
  public static let warningSoft    = Color("warningSoft", bundle: .designBundle)
  public static let warningBadgeBg = Color("warningBadgeBg", bundle: .designBundle)
  public static let warningBadgeFg = Color("warningBadgeFg", bundle: .designBundle)
  public static let danger         = Color("danger", bundle: .designBundle)
  public static let dangerFill     = Color("dangerFill", bundle: .designBundle)
  public static let dangerSoft     = Color("dangerSoft", bundle: .designBundle)
  public static let info           = Color("info", bundle: .designBundle)
  public static let infoSoft       = Color("infoSoft", bundle: .designBundle)

  // MARK: - 3. LetterRoost Brand Scale
  public static let brand      = Color("brand", bundle: .designBundle)
  public static let brandFill  = Color("brandFill", bundle: .designBundle)
  public static let brandHover = Color("brandHover", bundle: .designBundle)
  public static let brandSoft  = Color("brandSoft", bundle: .designBundle)

  // MARK: - 4. LetterRoost Domain Extension Colors
  public enum Domain: Sendable {
    public static let star        = Color("domainStar", bundle: .designBundle)
    public static let starIcon    = Color("domainStarIcon", bundle: .designBundle)
    public static let collect     = Color("domainCollect", bundle: .designBundle)
    public static let collectSoft = Color("domainCollectSoft", bundle: .designBundle)
    public static let archive     = Color("domainArchive", bundle: .designBundle)
    public static let ai          = Color("domainAi", bundle: .designBundle)
    public static let aiSoft      = Color("domainAiSoft", bundle: .designBundle)

    public struct AvatarPair: Sendable {
      public let background: Color
      public let foreground: Color

      public init(background: Color, foreground: Color) {
        self.background = background
        self.foreground = foreground
      }
    }

    public static let avatarPalette: [AvatarPair] = [
      AvatarPair(background: Color("domainAvatar0Bg", bundle: .designBundle), foreground: Color("domainAvatar0Fg", bundle: .designBundle)),
      AvatarPair(background: Color("domainAvatar1Bg", bundle: .designBundle), foreground: Color("domainAvatar1Fg", bundle: .designBundle)),
      AvatarPair(background: Color("domainAvatar2Bg", bundle: .designBundle), foreground: Color("domainAvatar2Fg", bundle: .designBundle)),
      AvatarPair(background: Color("domainAvatar3Bg", bundle: .designBundle), foreground: Color("domainAvatar3Fg", bundle: .designBundle)),
      AvatarPair(background: Color("domainAvatar4Bg", bundle: .designBundle), foreground: Color("domainAvatar4Fg", bundle: .designBundle)),
      AvatarPair(background: Color("domainAvatar5Bg", bundle: .designBundle), foreground: Color("domainAvatar5Fg", bundle: .designBundle)),
      AvatarPair(background: Color("domainAvatar6Bg", bundle: .designBundle), foreground: Color("domainAvatar6Fg", bundle: .designBundle)),
      AvatarPair(background: Color("domainAvatar7Bg", bundle: .designBundle), foreground: Color("domainAvatar7Fg", bundle: .designBundle)),
      AvatarPair(background: Color("domainAvatar8Bg", bundle: .designBundle), foreground: Color("domainAvatar8Fg", bundle: .designBundle)),
      AvatarPair(background: Color("domainAvatar9Bg", bundle: .designBundle), foreground: Color("domainAvatar9Fg", bundle: .designBundle))
    ]
  }

  // MARK: - 5. Spacing (4pt baseline)
  public enum Spacing: Sendable {
    public static let xs: CGFloat  = 4
    public static let sm: CGFloat  = 8
    public static let md: CGFloat  = 12
    public static let lg: CGFloat  = 16
    public static let xl: CGFloat  = 20
    public static let xxl: CGFloat = 24
  }

  // MARK: - 6. Corner Radius (use RoundedRectangle(cornerRadius: ..., style: .continuous))
  public enum Radius: Sendable {
    public static let xs: CGFloat      = 6
    public static let control: CGFloat = 8
    public static let banner: CGFloat  = 10
    public static let card: CGFloat    = 12
    public static let sheet: CGFloat   = 14
    public static let pill: CGFloat    = 9999
  }
}

// Smooth migration product alias example: public typealias LRTheme = DesignTokens
