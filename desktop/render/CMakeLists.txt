cmake_minimum_required(VERSION 3.21)
project(LandRemoteQtD3D11Surface LANGUAGES CXX)

option(LANDREMOTE_RENDER_SELFTEST "Build viewport and offscreen D3D11 surface tests" ${PROJECT_IS_TOP_LEVEL})
option(LANDREMOTE_HDR_SELFTEST "Build independent HDR composition and native PQ output tests" OFF)
option(LANDREMOTE_RENDER_GEOMETRY_ONLY "Build without Qt or D3D11" OFF)

add_library(landremote_viewport_geometry STATIC
    viewport_geometry.cpp include/landremote/render/viewport_geometry.h)
add_library(LandRemote::ViewportGeometry ALIAS landremote_viewport_geometry)
set_target_properties(landremote_viewport_geometry PROPERTIES AUTOMOC OFF)
target_compile_features(landremote_viewport_geometry PUBLIC cxx_std_17)
target_include_directories(landremote_viewport_geometry PUBLIC "${CMAKE_CURRENT_SOURCE_DIR}/include")

if(LANDREMOTE_RENDER_SELFTEST OR BUILD_TESTING)
    enable_testing()
    add_executable(viewport_geometry_test tests/viewport_geometry_test.cpp)
    set_target_properties(viewport_geometry_test PROPERTIES AUTOMOC OFF)
    target_link_libraries(viewport_geometry_test PRIVATE LandRemote::ViewportGeometry)
    add_test(NAME viewport_geometry_test COMMAND viewport_geometry_test)
endif()

if(LANDREMOTE_RENDER_GEOMETRY_ONLY OR NOT WIN32)
    return()
endif()
find_package(Qt6 6.8 REQUIRED COMPONENTS Quick)

add_library(landremote_qt_d3d11_surface STATIC d3d11_surface_item.cpp
    hdr_presenter.cpp hdr_compositor.hpp include/landremote/render/hdr_presenter.h
    include/landremote/render/frame_geometry.h include/landremote/render/d3d11_surface_item.h)
set_target_properties(landremote_qt_d3d11_surface PROPERTIES AUTOMOC ON)
add_library(LandRemote::QtD3D11Surface ALIAS landremote_qt_d3d11_surface)
target_compile_features(landremote_qt_d3d11_surface PUBLIC cxx_std_17)
target_include_directories(landremote_qt_d3d11_surface PUBLIC "${CMAKE_CURRENT_SOURCE_DIR}/include")
target_link_libraries(landremote_qt_d3d11_surface PUBLIC Qt6::Quick LandRemote::ViewportGeometry
    PRIVATE d3d11 dxgi user32)
target_compile_definitions(landremote_qt_d3d11_surface PRIVATE _WIN32_WINNT=0x0A00)

# Verify the real render target size when Qt provides its RHI headers.
if(TARGET Qt6::GuiPrivate)
    target_link_libraries(landremote_qt_d3d11_surface PRIVATE Qt6::GuiPrivate)
    target_compile_definitions(landremote_qt_d3d11_surface PRIVATE LANDREMOTE_VERIFY_SWAPCHAIN)
endif()

if(LANDREMOTE_RENDER_SELFTEST)
    add_executable(landremote_surface_selftest tests/surface_selftest.cpp)
    target_link_libraries(landremote_surface_selftest PRIVATE LandRemote::QtD3D11Surface d3d11)
    foreach(mode IN ITEMS warp hardware reject-software)
        add_test(NAME surface.${mode} COMMAND landremote_surface_selftest ${mode})
        set_tests_properties(surface.${mode} PROPERTIES SKIP_RETURN_CODE 77 TIMEOUT 30)
    endforeach()
endif()

if(LANDREMOTE_HDR_SELFTEST)
    enable_testing()
    add_executable(hdr_surface_test tests/hdr_surface_test.cpp)
    target_compile_definitions(hdr_surface_test PRIVATE _WIN32_WINNT=0x0A00)
    target_link_libraries(hdr_surface_test PRIVATE LandRemote::QtD3D11Surface d3d11 dxgi user32)
    foreach(mode IN ITEMS receipts warp hardware present)
        add_test(NAME hdr.surface.${mode} COMMAND hdr_surface_test ${mode})
        set_tests_properties(hdr.surface.${mode} PROPERTIES LABELS hdr SKIP_RETURN_CODE 77 TIMEOUT 30)
    endforeach()
endif()
