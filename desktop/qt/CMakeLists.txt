cmake_minimum_required(VERSION 3.21)
project(landremote_qt VERSION 0.3.5 LANGUAGES CXX)
set(LANDREMOTE_VERSION "${PROJECT_VERSION}" CACHE STRING "LandRemote application version")
set(LANDREMOTE_COMMIT "" CACHE STRING "LandRemote source revision")
if(NOT WIN32)
    message(FATAL_ERROR "This management shell requires Windows")
endif()
set(CMAKE_CXX_STANDARD 17)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_AUTOMOC ON)
set(CMAKE_AUTORCC ON)
if(MSVC)
    add_compile_options(/utf-8)
endif()
find_package(Qt6 6.8 REQUIRED COMPONENTS Widgets Quick Qml QuickControls2)
option(LANDREMOTE_BUILD_TESTS "Build isolated shell tests (not installed)" OFF)
option(BUILD_TESTING "Enable CTest" OFF)
if(LANDREMOTE_BUILD_TESTS)
    set(BUILD_TESTING ON)
endif()
include(CTest)
add_subdirectory(../decoder decoder)
add_library(desktop_shell STATIC bridge.cpp bridge.h shell.cpp shell.h
    assist_invite.cpp assist_invite.h
    desktop_instance_win.cpp desktop_instance_win.h
    frameless_win.cpp frameless_win.h theme_reveal_overlay.cpp theme_reveal_overlay.h
    remote_viewer_controller.cpp remote_viewer_win.cpp viewer_shortcuts.cpp viewer_pipe_client.cpp viewer_surface.cpp)
qt_add_resources(desktop_shell viewer_chrome
    PREFIX "/desktop" FILES ui/ViewerChrome.qml)
target_include_directories(desktop_shell PUBLIC ${CMAKE_CURRENT_SOURCE_DIR})
target_compile_definitions(desktop_shell PUBLIC
    LANDREMOTE_VERSION="${LANDREMOTE_VERSION}" LANDREMOTE_COMMIT="${LANDREMOTE_COMMIT}")
target_link_libraries(desktop_shell PUBLIC Qt6::Widgets Qt6::Quick Qt6::Qml LandRemote::QtSurfaceDecoder d3d11 user32 imm32 shcore gdi32 dwmapi comctl32 advapi32 wtsapi32 shell32)
qt_add_executable(landremote-qt WIN32 app.rc main.cpp shell.qrc ui/DiagPane.qml ui/SignalPane.qml ui/FileManagerDialog.qml ui/PairDeviceDialog.qml)
target_sources(landremote-qt PRIVATE ../components/HostGroupWorkspace.qml)
target_link_libraries(landremote-qt PRIVATE desktop_shell Qt6::QuickControls2)
if(LANDREMOTE_BUILD_TESTS)
    target_compile_definitions(landremote-qt PRIVATE LANDREMOTE_BUILD_TESTS)
endif()
install(TARGETS landremote-qt RUNTIME DESTINATION .)
install(FILES qt.conf DESTINATION .)
install(DIRECTORY fonts DESTINATION .)
if(BUILD_TESTING)
    # Only test runners need the source-tree fallback. Keep checkout paths out of releases.
    target_compile_definitions(desktop_shell PRIVATE LANDREMOTE_SOURCE_FONTS_DIR="${CMAKE_CURRENT_SOURCE_DIR}/fonts")
    add_subdirectory(tests)
    target_compile_definitions(viewer_pipe_test PRIVATE
        VIEWPORT_PIPE_GOLDEN="${CMAKE_CURRENT_SOURCE_DIR}/../../testdata/viewer-pipe-v2-viewport-golden.json")
    add_test(NAME qt_workspace_bounds COMMAND viewport_surface_test workspaceBounds viewportPreferences)
    set_tests_properties(qt_workspace_bounds PROPERTIES TIMEOUT 30 ENVIRONMENT
        "QT_QPA_PLATFORM=offscreen;QT_QUICK_BACKEND=rhi;QT_SCALE_FACTOR=1;QT_QUICK_CONTROLS_STYLE=Basic;QML_DISABLE_DISK_CACHE=1")
    # Bridge launches the adjacent landremote.exe. Isolate the diagnostics
    # fixture from the full desktop simulator and the deployable executable.
    add_executable(diag_fixture fake_bridge.cpp)
    target_link_libraries(diag_fixture PRIVATE Qt6::Core)
    set_target_properties(diag_fixture PROPERTIES OUTPUT_NAME landremote
        RUNTIME_OUTPUT_DIRECTORY "${CMAKE_CURRENT_BINARY_DIR}/tests/diag")
    add_dependencies(shell_test diag_fixture)
    set(diag_runner "$<TARGET_FILE_DIR:diag_fixture>/shell_test.exe")
    add_test(NAME qt_shell_diag_setup COMMAND ${CMAKE_COMMAND} -E copy_if_different "$<TARGET_FILE:shell_test>" "${diag_runner}")
    set_tests_properties(qt_shell_diag_setup PROPERTIES FIXTURES_SETUP diag_runner)
    add_test(NAME qt_shell_diag COMMAND "${diag_runner}" diagnosticSettings)
    set_tests_properties(qt_shell_diag PROPERTIES TIMEOUT 30 FIXTURES_REQUIRED diag_runner WORKING_DIRECTORY "${CMAKE_CURRENT_BINARY_DIR}/tests"
        ENVIRONMENT "QT_QPA_PLATFORM=offscreen;QT_QUICK_BACKEND=software;QT_QUICK_CONTROLS_STYLE=Basic;QML_DISABLE_DISK_CACHE=1;QT_QPA_FONTDIR=$ENV{WINDIR}/Fonts")
endif()
