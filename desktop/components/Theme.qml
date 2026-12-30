pragma Singleton
import QtQuick

// One palette per QML engine, shared by the workbench, popups and viewer.
QtObject {
    property bool darkMode: false
    readonly property color canvas: darkMode ? "#121315" : "#F5F5F7"
    readonly property color sidebar: canvas
    readonly property color surface: darkMode ? "#1A1B1E" : "#FFFFFF"
    readonly property color inset: darkMode ? "#222428" : "#F5F5F7"
    readonly property color groupSurface: inset
    readonly property color controlSurface: darkMode ? "#2B2E34" : "#FFFFFF"
    readonly property color topHighlight: darkMode ? "#1FFFFFFF" : "#B3FFFFFF"
    readonly property color shadowColor: darkMode ? "#73000000" : "#1F000000"
    readonly property color knobShadow: "#10000000"
    readonly property color knobRim: darkMode ? "#47000000" : "#29000000"
    readonly property color knobDisabled: darkMode ? "#9399A3" : "#F5F5F7"
    // The off-state boundary is the track in dark mode and its outline in light mode.
    readonly property color switchTrackOff: darkMode ? "#696F7B" : "#898D97"
    readonly property color switchTrackOffHover: darkMode ? "#787E8C" : "#767B86"
    readonly property color switchTrackOffFill: darkMode ? switchTrackOff : "#E5E7EC"
    readonly property color switchTrackOffFillHover: darkMode ? switchTrackOffHover : "#D9DCE3"
    readonly property color switchTrackOffBorder: darkMode ? "transparent" : switchTrackOff
    readonly property color switchTrackOffBorderHover: darkMode ? "transparent" : switchTrackOffHover
    readonly property color switchTrackDisabled: darkMode ? "#2C2F36" : "#DCDEE4"
    readonly property color sliderTrackOff: darkMode ? "#686E7A" : "#898E98"
    readonly property color segmentedTrack: darkMode ? "#14161A" : "#E5E7EC"
    readonly property color segmentedThumb: darkMode ? "#343A46" : "#FFFFFF"
    readonly property color segmentedThumbBorder: darkMode ? "#33FFFFFF" : "#18000000"
    readonly property color hoverSurface: darkMode ? "#282B31" : "#EBECEF"
    readonly property color rowSelected: darkMode ? "#30343D" : "#E4E6EC"
    readonly property color pressedSurface: darkMode ? "#383D47" : "#DCDFE7"
    readonly property color line: darkMode ? "#14FFFFFF" : "#14000000"
    readonly property color lineStrong: darkMode ? "#21FFFFFF" : "#24000000"
    readonly property color ink: darkMode ? "#F5F5F7" : "#1D1D1F"
    readonly property color secondary: darkMode ? "#9A9FA8" : "#6E6E73"
    readonly property color selectedSecondary: darkMode ? "#B8BECA" : "#595960"
    readonly property color placeholderInk: darkMode ? "#8F95A1" : "#68686F"
    readonly property color muted: darkMode ? "#6F7580" : "#86868B"
    readonly property color scrim: darkMode ? "#70000000" : "#570E1117"

    readonly property color primary: darkMode ? "#3465E8" : "#0038C2"
    readonly property color hover: darkMode ? "#3E6DF0" : "#002EA3"
    readonly property color pressed: darkMode ? "#2954CC" : "#002585"
    readonly property color primaryText: "#FFFFFF"
    readonly property color primaryDisabledBg: darkMode ? "#1D2C52" : "#B8CCF5"
    readonly property color primaryDisabledText: darkMode ? "#8FA4D8" : "#2E4E9E"
    readonly property color primaryDisabledBorder: darkMode ? "#2A4078" : "#9DB8F0"
    readonly property color accent: darkMode ? "#4C7BFF" : "#1A56E8"
    readonly property color indicator: darkMode ? accent : primary
    readonly property color indicatorHover: darkMode ? "#6B93FF" : hover
    readonly property color focusRing: darkMode ? accentText : accent
    readonly property color accentText: darkMode ? "#8AB0FF" : "#0038C2"
    readonly property color accentSoft: darkMode ? "#1C2744" : "#EBF1FF"
    readonly property color tint: accentSoft
    readonly property color tintBorder: darkMode ? "#324C8A" : "#C2D4FF"

    readonly property color online: darkMode ? "#46C987" : "#14804A"
    readonly property color onlineText: darkMode ? "#87DBB4" : "#12633F"
    readonly property color onlineBg: darkMode ? "#173026" : "#EAF6EF"
    readonly property color onlineBorder: darkMode ? "#315645" : "#BDE3CF"
    readonly property color warning: darkMode ? "#F0B44C" : "#B86B00"
    readonly property color warningText: darkMode ? "#F5CD8C" : "#82490B"
    readonly property color warningBg: darkMode ? "#34291B" : "#FFF5E5"
    readonly property color warningBorder: darkMode ? "#604B2E" : "#EED6AC"
    readonly property color danger: darkMode ? "#FF7B84" : "#C92A38"
    readonly property color dangerSolid: "#D12F3D"
    readonly property color dangerPressed: "#B12230"
    readonly property color dangerBg: darkMode ? "#3B2025" : "#FDEEEF"
    readonly property color dangerBorder: darkMode ? "#74393F" : "#F0BFC3"

    // HUD controls sit over video in both modes, so their backdrop stays dark.
    readonly property color videoCanvas: "#0C0D10"
    readonly property color glass: "#E614161A"
    readonly property color glassBorder: "#1FFFFFFF"
    readonly property color glassHover: "#262A33"
    readonly property color glassText: "#F5F6F8"
    readonly property color glassSecondary: "#C4C9D2"
    readonly property color glassWarning: "#F5CD8C"
    readonly property color glassDanger: "#FFA8AB"
    readonly property color glassOnline: "#87DBB4"
    readonly property color midnight: "#14161A"

    readonly property var families: Qt.fontFamilies()
    readonly property string fontFamily: families.includes("Inter") ? "Inter" : "Microsoft YaHei UI"
    readonly property string monoFontFamily: families.includes("JetBrains Mono") ? "JetBrains Mono" : "Consolas"
    readonly property int caption: 12
    readonly property int compact: 13
    readonly property int body: 14
    readonly property int title: 17
    readonly property int heading: 20
    readonly property int smallRadius: 5
    readonly property int radius: 7
    readonly property int cardRadius: 10
    readonly property int largeRadius: 12

    readonly property int spacingXs: 4
    readonly property int spacingSm: 8
    readonly property int spacingMd: 12
    readonly property int spacingLg: 16
    readonly property int groupSpacing: spacingLg
    readonly property int controlHeightSm: 28
    readonly property int controlHeightMd: 32
    readonly property int controlHeightLg: 34

    // Existing controls use the original names for these same measures.
    readonly property int spaceXS: spacingXs
    readonly property int spaceSM: spacingSm
    readonly property int spaceMD: spacingMd
    readonly property int spaceLG: spacingLg
    readonly property int spaceXL: 20
    readonly property int spaceXXL: 24
    readonly property int compactControlHeight: controlHeightSm
    readonly property int controlHeight: controlHeightMd
    readonly property int primaryActionHeight: controlHeightLg
    readonly property int rowHeight: 42
    readonly property int dialogPadding: spaceXL
    readonly property int dialogActionSpacing: spaceSM

    readonly property int motion: 100
    readonly property int refreshPeriod: 720
    readonly property int refreshFinish: 560
    readonly property int refreshMinFinish: 180
    readonly property int celestialRotate: 350
    readonly property int celestialScale: 180
    readonly property int starRise: 320
    readonly property int starFade: 540
    readonly property int starDelay: 230
}
