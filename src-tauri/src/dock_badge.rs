use std::path::{Path, PathBuf};

#[cfg(target_os = "macos")]
mod macos {
    use super::*;
    use objc2::AnyThread;
    use objc2_app_kit::{
        NSBezierPath, NSColor, NSCompositingOperation, NSFont, NSFontAttributeName,
        NSForegroundColorAttributeName, NSImage, NSWorkspace, NSWorkspaceIconCreationOptions,
    };
    use objc2_foundation::{NSDictionary, NSPoint, NSRect, NSSize, NSString};
    use std::fs;
    use std::process::Command;

    const ICON_CANVAS_SIZE: f64 = 512.0;

    fn enclosing_app_bundle(executable: &Path) -> Option<PathBuf> {
        executable
            .ancestors()
            .find(|path| path.extension().and_then(|value| value.to_str()) == Some("app"))
            .map(Path::to_path_buf)
    }

    fn bundle_version(app_bundle: &Path) -> String {
        let plist = app_bundle.join("Contents/Info.plist");
        if !plist.is_file() {
            return String::new();
        }
        let output = Command::new("/usr/bin/plutil")
            .args([
                "-extract",
                "CFBundleShortVersionString",
                "raw",
                "-o",
                "-",
            ])
            .arg(&plist)
            .output();
        match output {
            Ok(out) if out.status.success() => String::from_utf8_lossy(&out.stdout).trim().to_string(),
            _ => String::new(),
        }
    }

    fn parse_hex_color(hex: &str) -> (f64, f64, f64) {
        let raw = hex.trim().trim_start_matches('#');
        if raw.len() != 6 {
            return (47.0 / 255.0, 123.0 / 255.0, 1.0);
        }
        let r = u8::from_str_radix(&raw[0..2], 16).unwrap_or(47) as f64 / 255.0;
        let g = u8::from_str_radix(&raw[2..4], 16).unwrap_or(123) as f64 / 255.0;
        let b = u8::from_str_radix(&raw[4..6], 16).unwrap_or(255) as f64 / 255.0;
        (r, g, b)
    }

    fn badge_text_color(r: f64, g: f64, b: f64) -> objc2::rc::Retained<NSColor> {
        let luminance = 0.2126 * r + 0.7152 * g + 0.0722 * b;
        if luminance > 0.62 {
            NSColor::colorWithSRGBRed_green_blue_alpha(0.08, 0.11, 0.16, 1.0)
        } else {
            NSColor::whiteColor()
        }
    }

    fn build_badged_image(
        source_app: &Path,
        color_hex: &str,
        badge_text: &str,
    ) -> Result<objc2::rc::Retained<NSImage>, String> {
        let workspace = NSWorkspace::sharedWorkspace();
        let source_path = NSString::from_str(&source_app.to_string_lossy());
        let base_icon = workspace.iconForFile(&source_path);

        let canvas_size = NSSize::new(ICON_CANVAS_SIZE, ICON_CANVAS_SIZE);
        let canvas = NSImage::initWithSize(NSImage::alloc(), canvas_size);

        let (r, g, b) = parse_hex_color(color_hex);
        let fill_color = NSColor::colorWithSRGBRed_green_blue_alpha(r, g, b, 1.0);
        let text_color = badge_text_color(r, g, b);
        let char_count = badge_text.chars().count();
        let is_wide = char_count >= 2;

        // Draw in a Claude-Magpie style: crisp white outer ring/pill in bottom-right
        // with the environment theme color fill and bold centered label.
        let badge_height = 204.0;
        let badge_width = if is_wide { 276.0 } else { 204.0 };
        let margin_right = 18.0;
        let margin_bottom = 18.0;
        let outer_rect = NSRect::new(
            NSPoint::new(ICON_CANVAS_SIZE - badge_width - margin_right, margin_bottom),
            NSSize::new(badge_width, badge_height),
        );
        let border = 14.0;
        let inner_rect = NSRect::new(
            NSPoint::new(outer_rect.origin.x + border, outer_rect.origin.y + border),
            NSSize::new(
                outer_rect.size.width - border * 2.0,
                outer_rect.size.height - border * 2.0,
            ),
        );

        let font_size = if is_wide { 88.0 } else { 112.0 };
        let text_ns = NSString::from_str(badge_text);
        let pingfang = NSString::from_str("PingFangSC-Semibold");
        let font = NSFont::fontWithName_size(&pingfang, font_size)
            .unwrap_or_else(|| NSFont::boldSystemFontOfSize(font_size));

        unsafe {
            #[allow(deprecated)]
            canvas.lockFocus();

            let full_rect = NSRect::new(NSPoint::new(0.0, 0.0), canvas_size);
            base_icon.drawInRect_fromRect_operation_fraction(
                full_rect,
                NSRect::new(NSPoint::new(0.0, 0.0), NSSize::new(0.0, 0.0)),
                NSCompositingOperation::SourceOver,
                1.0,
            );

            // White outer border (Claude Magpie style halo)
            NSColor::whiteColor().setFill();
            let outer_path = if is_wide {
                NSBezierPath::bezierPathWithRoundedRect_xRadius_yRadius(
                    outer_rect,
                    badge_height / 2.0,
                    badge_height / 2.0,
                )
            } else {
                NSBezierPath::bezierPathWithOvalInRect(outer_rect)
            };
            outer_path.fill();

            // Colored inner circle/pill
            fill_color.setFill();
            let inner_path = if is_wide {
                NSBezierPath::bezierPathWithRoundedRect_xRadius_yRadius(
                    inner_rect,
                    inner_rect.size.height / 2.0,
                    inner_rect.size.height / 2.0,
                )
            } else {
                NSBezierPath::bezierPathWithOvalInRect(inner_rect)
            };
            inner_path.fill();

            // Centered bold text
            let attrs = NSDictionary::from_slices(
                &[NSFontAttributeName, NSForegroundColorAttributeName],
                &[font.as_ref(), text_color.as_ref()],
            );
            use objc2_app_kit::NSStringDrawing;
            let text_size = text_ns.sizeWithAttributes(Some(&attrs));
            let text_point = NSPoint::new(
                inner_rect.origin.x + (inner_rect.size.width - text_size.width) / 2.0,
                inner_rect.origin.y + (inner_rect.size.height - text_size.height) / 2.0 + 2.0,
            );
            text_ns.drawAtPoint_withAttributes(text_point, Some(&attrs));

            #[allow(deprecated)]
            canvas.unlockFocus();
        }

        Ok(canvas)
    }

    fn clone_app_bundle(source_app: &Path, target_app: &Path) -> Result<(), String> {
        let parent = target_app
            .parent()
            .ok_or_else(|| "无法创建浏览器包装目录".to_string())?;
        fs::create_dir_all(parent).map_err(|error| format!("创建浏览器包装目录失败: {error}"))?;
        if target_app.exists() {
            fs::remove_dir_all(target_app)
                .map_err(|error| format!("清理旧浏览器包装目录失败: {error}"))?;
        }

        // APFS Copy-on-Write clone: nearly instant and takes virtually zero extra disk space,
        // while keeping the vendor's original code signature intact for Chrome helper processes.
        let status = Command::new("/bin/cp")
            .args(["-c", "-R"])
            .arg(source_app)
            .arg(target_app)
            .status()
            .map_err(|error| format!("克隆浏览器包失败: {error}"))?;
        if status.success() {
            return Ok(());
        }

        let fallback = Command::new("/usr/bin/ditto")
            .arg(source_app)
            .arg(target_app)
            .status()
            .map_err(|error| format!("复制浏览器包失败: {error}"))?;
        if !fallback.success() {
            return Err("无法复制浏览器包用于设置 Dock 图标".to_string());
        }
        Ok(())
    }

    fn process_using_path(path: &Path) -> bool {
        let needle = path.to_string_lossy().to_string();
        let Ok(output) = Command::new("/bin/ps")
            .args(["-ax", "-ww", "-o", "command="])
            .output()
        else {
            return false;
        };
        String::from_utf8_lossy(&output.stdout)
            .lines()
            .any(|line| line.contains(&needle))
    }

    pub fn prepare_executable(
        app_data_dir: &Path,
        browser_exec: &Path,
        browser_slug: &str,
        env_key: &str,
        color_hex: &str,
        badge_text: &str,
    ) -> Result<PathBuf, String> {
        let Some(source_app) = enclosing_app_bundle(browser_exec) else {
            return Ok(browser_exec.to_path_buf());
        };
        let Ok(relative_exec) = browser_exec.strip_prefix(&source_app) else {
            return Ok(browser_exec.to_path_buf());
        };
        let Some(bundle_name) = source_app.file_name() else {
            return Ok(browser_exec.to_path_buf());
        };

        let wrapper_dir = app_data_dir
            .join("dock-apps")
            .join(format!("{browser_slug}-{env_key}"));
        let wrapper_app = wrapper_dir.join(bundle_name);
        let wrapper_exec = wrapper_app.join(relative_exec);
        let version_file = wrapper_dir.join(".version");
        let icon_stamp_file = wrapper_dir.join(".icon-stamp");

        let source_version = bundle_version(&source_app);
        let version_stamp = format!("{}\n{}", source_app.display(), source_version);
        let icon_stamp = format!("{version_stamp}\n{color_hex}\n{badge_text}");

        let current_version_stamp = fs::read_to_string(&version_file).unwrap_or_default();
        let needs_clone = !wrapper_exec.is_file() || current_version_stamp != version_stamp;

        if needs_clone {
            if process_using_path(&wrapper_app) {
                // Keep running wrapper intact; only refresh its icon if needed.
                let current_icon_stamp = fs::read_to_string(&icon_stamp_file).unwrap_or_default();
                if current_icon_stamp != icon_stamp {
                    if let Ok(image) = build_badged_image(&source_app, color_hex, badge_text) {
                        let workspace = NSWorkspace::sharedWorkspace();
                        let target_path = NSString::from_str(&wrapper_app.to_string_lossy());
                        let _ = workspace.setIcon_forFile_options(
                            Some(&image),
                            &target_path,
                            NSWorkspaceIconCreationOptions::empty(),
                        );
                        let _ = fs::write(&icon_stamp_file, &icon_stamp);
                    }
                }
                return Ok(wrapper_exec);
            }
            clone_app_bundle(&source_app, &wrapper_app)?;
            let _ = fs::write(&version_file, &version_stamp);
        }

        let current_icon_stamp = fs::read_to_string(&icon_stamp_file).unwrap_or_default();
        if needs_clone || current_icon_stamp != icon_stamp {
            let image = build_badged_image(&source_app, color_hex, badge_text)?;
            let workspace = NSWorkspace::sharedWorkspace();
            let target_path = NSString::from_str(&wrapper_app.to_string_lossy());
            let ok = workspace.setIcon_forFile_options(
                Some(&image),
                &target_path,
                NSWorkspaceIconCreationOptions::empty(),
            );
            if !ok {
                return Err("设置浏览器 Dock 角标图标失败".to_string());
            }
            let _ = fs::write(&icon_stamp_file, &icon_stamp);
        }

        Ok(wrapper_exec)
    }
}

#[cfg(target_os = "windows")]
mod windows {
    use std::ffi::c_void;
    use std::path::Path;
    use std::ptr::null_mut;
    use std::sync::atomic::{AtomicU64, Ordering};
    use std::thread;
    use std::time::{Duration, Instant};

    use windows_sys::core::BOOL;
    use windows_sys::Win32::Foundation::{CloseHandle, HWND, LPARAM, RECT, WAIT_TIMEOUT};
    use windows_sys::Win32::Graphics::Gdi::{
        CreateBitmap, CreateCompatibleDC, CreateDIBSection, CreateFontW, DeleteDC, DeleteObject,
        DrawTextW, SelectObject, SetBkColor, SetBkMode, SetTextColor, ANTIALIASED_QUALITY,
        BITMAPINFO, BITMAPINFOHEADER, BI_RGB, CLIP_DEFAULT_PRECIS, DEFAULT_CHARSET,
        DEFAULT_PITCH, DIB_RGB_COLORS, DT_CENTER, DT_NOCLIP, DT_SINGLELINE, DT_VCENTER,
        FF_DONTCARE, FW_BOLD, HBITMAP, HFONT, OUT_TT_PRECIS, TRANSPARENT,
    };
    use windows_sys::Win32::System::Threading::{OpenProcess, WaitForSingleObject};
    use windows_sys::Win32::UI::Shell::ExtractIconExW;
    use windows_sys::Win32::UI::WindowsAndMessaging::{
        CreateIconIndirect, DestroyIcon, DrawIconEx, EnumWindows, GetWindow,
        GetWindowThreadProcessId, IsWindowVisible, SendMessageTimeoutW, DI_NORMAL, GW_OWNER,
        HICON, ICONINFO, ICON_BIG, ICON_SMALL, SMTO_ABORTIFHUNG, WM_GETICON, WM_SETICON,
    };

    const SYNCHRONIZE: u32 = 0x0010_0000;

    static INTERNAL_GEN: AtomicU64 = AtomicU64::new(0);
    static EXTERNAL_GEN: AtomicU64 = AtomicU64::new(0);

    fn gen_slot(env_key: &str) -> &'static AtomicU64 {
        if env_key == "internal" {
            &INTERNAL_GEN
        } else {
            &EXTERNAL_GEN
        }
    }

    fn to_wide(value: &str) -> Vec<u16> {
        value.encode_utf16().chain(std::iter::once(0)).collect()
    }

    fn parse_hex_rgb(hex: &str) -> (u8, u8, u8) {
        let raw = hex.trim().trim_start_matches('#');
        if raw.len() != 6 {
            return (47, 123, 255);
        }
        let r = u8::from_str_radix(&raw[0..2], 16).unwrap_or(47);
        let g = u8::from_str_radix(&raw[2..4], 16).unwrap_or(123);
        let b = u8::from_str_radix(&raw[4..6], 16).unwrap_or(255);
        (r, g, b)
    }

    fn text_rgb_for(r: u8, g: u8, b: u8) -> (u8, u8, u8) {
        let lum = 0.2126 * (r as f32 / 255.0)
            + 0.7152 * (g as f32 / 255.0)
            + 0.0722 * (b as f32 / 255.0);
        if lum > 0.62 {
            (20, 28, 41)
        } else {
            (255, 255, 255)
        }
    }

    fn sdf_rounded_rect(x: f32, y: f32, cx: f32, cy: f32, hx: f32, hy: f32, radius: f32) -> f32 {
        let qx = (x - cx).abs() - (hx - radius);
        let qy = (y - cy).abs() - (hy - radius);
        let outside = (qx.max(0.0).powi(2) + qy.max(0.0).powi(2)).sqrt();
        let inside = qx.max(qy).min(0.0);
        outside + inside - radius
    }

    fn blend_over(dst: &mut [u8; 4], sr: u8, sg: u8, sb: u8, sa: f32) {
        let sa = sa.clamp(0.0, 1.0);
        if sa <= 0.0 {
            return;
        }
        let da = dst[3] as f32 / 255.0;
        let out_a = sa + da * (1.0 - sa);
        if out_a <= 0.0 {
            return;
        }
        let blend = |s: u8, d: u8| -> u8 {
            (((s as f32) * sa + (d as f32) * da * (1.0 - sa)) / out_a)
                .round()
                .clamp(0.0, 255.0) as u8
        };
        dst[0] = blend(sr, dst[0]);
        dst[1] = blend(sg, dst[1]);
        dst[2] = blend(sb, dst[2]);
        dst[3] = (out_a * 255.0).round().clamp(0.0, 255.0) as u8;
    }

    // Extract the browser executable's primary icon as an RGBA canvas (size x size).
    unsafe fn render_browser_base_rgba(browser_exec: &Path, size: usize) -> Vec<[u8; 4]> {
        let mut canvas = vec![[0u8; 4]; size * size];
        let wide_path = to_wide(&browser_exec.to_string_lossy());
        let mut hicon: HICON = null_mut();
        let extracted = ExtractIconExW(wide_path.as_ptr(), 0, &mut hicon, null_mut(), 1);
        if extracted == 0 || hicon.is_null() {
            return canvas;
        }

        let hdc = CreateCompatibleDC(null_mut());
        if hdc.is_null() {
            DestroyIcon(hicon);
            return canvas;
        }
        let mut bmi: BITMAPINFO = std::mem::zeroed();
        bmi.bmiHeader.biSize = std::mem::size_of::<BITMAPINFOHEADER>() as u32;
        bmi.bmiHeader.biWidth = size as i32;
        bmi.bmiHeader.biHeight = -(size as i32);
        bmi.bmiHeader.biPlanes = 1;
        bmi.bmiHeader.biBitCount = 32;
        bmi.bmiHeader.biCompression = BI_RGB;

        let mut bits: *mut c_void = null_mut();
        let hbm: HBITMAP = CreateDIBSection(hdc, &bmi, DIB_RGB_COLORS, &mut bits, null_mut(), 0);
        if !hbm.is_null() && !bits.is_null() {
            let old_bm = SelectObject(hdc, hbm as *mut c_void);
            let _ = DrawIconEx(
                hdc,
                0,
                0,
                hicon,
                size as i32,
                size as i32,
                0,
                null_mut(),
                DI_NORMAL,
            );
            let raw = std::slice::from_raw_parts(bits as *const u8, size * size * 4);
            let mut has_alpha = false;
            for i in 0..(size * size) {
                if raw[i * 4 + 3] != 0 {
                    has_alpha = true;
                    break;
                }
            }
            for i in 0..(size * size) {
                let b = raw[i * 4];
                let g = raw[i * 4 + 1];
                let r = raw[i * 4 + 2];
                let a = if has_alpha {
                    raw[i * 4 + 3]
                } else if r != 0 || g != 0 || b != 0 {
                    255
                } else {
                    0
                };
                canvas[i] = [r, g, b, a];
            }
            SelectObject(hdc, old_bm);
            DeleteObject(hbm as *mut c_void);
        }
        DeleteDC(hdc);
        DestroyIcon(hicon);
        canvas
    }

    unsafe fn render_text_mask(
        width: usize,
        height: usize,
        badge_text: &str,
        font_px: i32,
    ) -> Vec<u8> {
        let mut mask = vec![0u8; width * height];
        let hdc = CreateCompatibleDC(null_mut());
        if hdc.is_null() {
            return mask;
        }
        let mut bmi: BITMAPINFO = std::mem::zeroed();
        bmi.bmiHeader.biSize = std::mem::size_of::<BITMAPINFOHEADER>() as u32;
        bmi.bmiHeader.biWidth = width as i32;
        bmi.bmiHeader.biHeight = -(height as i32);
        bmi.bmiHeader.biPlanes = 1;
        bmi.bmiHeader.biBitCount = 32;
        bmi.bmiHeader.biCompression = BI_RGB;

        let mut bits: *mut c_void = null_mut();
        let hbm: HBITMAP = CreateDIBSection(hdc, &bmi, DIB_RGB_COLORS, &mut bits, null_mut(), 0);
        if hbm.is_null() || bits.is_null() {
            DeleteDC(hdc);
            return mask;
        }
        let old_bm = SelectObject(hdc, hbm as *mut c_void);
        let face = to_wide("Microsoft YaHei UI");
        let hfont: HFONT = CreateFontW(
            -font_px,
            0,
            0,
            0,
            FW_BOLD as i32,
            0,
            0,
            0,
            DEFAULT_CHARSET as u32,
            OUT_TT_PRECIS as u32,
            CLIP_DEFAULT_PRECIS as u32,
            ANTIALIASED_QUALITY as u32,
            (DEFAULT_PITCH | FF_DONTCARE) as u32,
            face.as_ptr(),
        );
        let old_font = if !hfont.is_null() {
            SelectObject(hdc, hfont as *mut c_void)
        } else {
            null_mut()
        };

        SetBkColor(hdc, 0x0000_0000);
        SetBkMode(hdc, TRANSPARENT as i32);
        SetTextColor(hdc, 0x00FF_FFFF);

        let text_wide: Vec<u16> = badge_text.encode_utf16().collect();
        let mut rect = RECT {
            left: 0,
            top: 0,
            right: width as i32,
            bottom: height as i32,
        };
        DrawTextW(
            hdc,
            text_wide.as_ptr(),
            text_wide.len() as i32,
            &mut rect,
            DT_CENTER | DT_VCENTER | DT_SINGLELINE | DT_NOCLIP,
        );

        let raw = std::slice::from_raw_parts(bits as *const u8, width * height * 4);
        for i in 0..(width * height) {
            let b = raw[i * 4];
            let g = raw[i * 4 + 1];
            let r = raw[i * 4 + 2];
            mask[i] = r.max(g).max(b);
        }

        if !old_font.is_null() {
            SelectObject(hdc, old_font);
        }
        if !hfont.is_null() {
            DeleteObject(hfont as *mut c_void);
        }
        SelectObject(hdc, old_bm);
        DeleteObject(hbm as *mut c_void);
        DeleteDC(hdc);
        mask
    }

    unsafe fn hicon_from_rgba(rgba: &[[u8; 4]], src_size: usize, dst_size: usize) -> Option<HICON> {
        let hdc = CreateCompatibleDC(null_mut());
        if hdc.is_null() {
            return None;
        }
        let mut bmi: BITMAPINFO = std::mem::zeroed();
        bmi.bmiHeader.biSize = std::mem::size_of::<BITMAPINFOHEADER>() as u32;
        bmi.bmiHeader.biWidth = dst_size as i32;
        bmi.bmiHeader.biHeight = -(dst_size as i32);
        bmi.bmiHeader.biPlanes = 1;
        bmi.bmiHeader.biBitCount = 32;
        bmi.bmiHeader.biCompression = BI_RGB;

        let mut bits: *mut c_void = null_mut();
        let color_bm = CreateDIBSection(hdc, &bmi, DIB_RGB_COLORS, &mut bits, null_mut(), 0);
        if color_bm.is_null() || bits.is_null() {
            DeleteDC(hdc);
            return None;
        }

        let dst = std::slice::from_raw_parts_mut(bits as *mut u8, dst_size * dst_size * 4);
        let scale = src_size as f32 / dst_size as f32;
        for y in 0..dst_size {
            let y0 = (y as f32 * scale).floor() as usize;
            let y1 = (((y + 1) as f32 * scale).ceil() as usize).min(src_size);
            for x in 0..dst_size {
                let x0 = (x as f32 * scale).floor() as usize;
                let x1 = (((x + 1) as f32 * scale).ceil() as usize).min(src_size);
                let mut sum_r = 0.0f32;
                let mut sum_g = 0.0f32;
                let mut sum_b = 0.0f32;
                let mut sum_a = 0.0f32;
                let mut count = 0.0f32;
                for sy in y0..y1.max(y0 + 1) {
                    for sx in x0..x1.max(x0 + 1) {
                        let p = rgba[sy.min(src_size - 1) * src_size + sx.min(src_size - 1)];
                        let a = p[3] as f32 / 255.0;
                        sum_r += p[0] as f32 * a;
                        sum_g += p[1] as f32 * a;
                        sum_b += p[2] as f32 * a;
                        sum_a += a;
                        count += 1.0;
                    }
                }
                let avg_a = (sum_a / count).clamp(0.0, 1.0);
                let idx = (y * dst_size + x) * 4;
                if avg_a > 0.0 {
                    dst[idx] = (sum_b / count).round().clamp(0.0, 255.0) as u8;
                    dst[idx + 1] = (sum_g / count).round().clamp(0.0, 255.0) as u8;
                    dst[idx + 2] = (sum_r / count).round().clamp(0.0, 255.0) as u8;
                    dst[idx + 3] = (avg_a * 255.0).round().clamp(0.0, 255.0) as u8;
                }
            }
        }

        // Properly zero-initialized 1-bit AND mask (all 0s => alpha channel controls transparency).
        let stride = ((dst_size + 15) / 16) * 2;
        let zero_mask = vec![0u8; stride * dst_size];
        let mask_bm = CreateBitmap(
            dst_size as i32,
            dst_size as i32,
            1,
            1,
            zero_mask.as_ptr() as *const c_void,
        );
        let icon_info = ICONINFO {
            fIcon: 1,
            xHotspot: 0,
            yHotspot: 0,
            hbmMask: mask_bm,
            hbmColor: color_bm,
        };
        let hicon = CreateIconIndirect(&icon_info);

        if !mask_bm.is_null() {
            DeleteObject(mask_bm as *mut c_void);
        }
        DeleteObject(color_bm as *mut c_void);
        DeleteDC(hdc);

        if hicon.is_null() {
            None
        } else {
            Some(hicon)
        }
    }

    unsafe fn create_composite_hicons(
        browser_exec: &Path,
        color_hex: &str,
        badge_text: &str,
    ) -> Option<(HICON, HICON)> {
        const HI: usize = 96;
        let mut canvas = render_browser_base_rgba(browser_exec, HI);

        let (fill_r, fill_g, fill_b) = parse_hex_rgb(color_hex);
        let (txt_r, txt_g, txt_b) = text_rgb_for(fill_r, fill_g, fill_b);
        let is_wide = badge_text.chars().count() >= 2;

        // Bottom-right badge matching macOS Claude-Magpie aesthetic.
        let badge_h: f32 = 52.0;
        let badge_w: f32 = if is_wide { 68.0 } else { 52.0 };
        let margin: f32 = 2.0;
        let cx = HI as f32 - badge_w / 2.0 - margin;
        let cy = HI as f32 - badge_h / 2.0 - margin;
        let outer_hx = badge_w / 2.0;
        let outer_hy = badge_h / 2.0;
        let outer_r = outer_hy;
        let border = 4.5;
        let inner_hx = outer_hx - border;
        let inner_hy = outer_hy - border;
        let inner_r = inner_hy;

        let mask_w = badge_w.ceil() as usize;
        let mask_h = badge_h.ceil() as usize;
        let font_px = if is_wide { 24 } else { 32 };
        let text_mask = render_text_mask(mask_w, mask_h, badge_text, font_px);
        let mask_origin_x = (cx - mask_w as f32 / 2.0).round() as i32;
        let mask_origin_y = (cy - mask_h as f32 / 2.0).round() as i32;

        for y in 0..HI {
            for x in 0..HI {
                let px = x as f32 + 0.5;
                let py = y as f32 + 0.5;
                let d_outer = sdf_rounded_rect(px, py, cx, cy, outer_hx, outer_hy, outer_r);
                let a_outer = (0.5 - d_outer).clamp(0.0, 1.0);
                let pixel = &mut canvas[y * HI + x];
                if a_outer > 0.0 {
                    blend_over(pixel, 255, 255, 255, a_outer);
                }
                let d_inner = sdf_rounded_rect(px, py, cx, cy, inner_hx, inner_hy, inner_r);
                let a_inner = (0.5 - d_inner).clamp(0.0, 1.0);
                if a_inner > 0.0 {
                    blend_over(pixel, fill_r, fill_g, fill_b, a_inner);
                    let mx = x as i32 - mask_origin_x;
                    let my = y as i32 - mask_origin_y;
                    if mx >= 0 && mx < mask_w as i32 && my >= 0 && my < mask_h as i32 {
                        let ta = text_mask[my as usize * mask_w + mx as usize] as f32 / 255.0;
                        if ta > 0.0 {
                            blend_over(pixel, txt_r, txt_g, txt_b, ta * a_inner);
                        }
                    }
                }
            }
        }

        let big = hicon_from_rgba(&canvas, HI, 48)?;
        let small = hicon_from_rgba(&canvas, HI, 16).unwrap_or(big);
        Some((big, small))
    }

    struct EnumTarget {
        pid: u32,
        hwnds: Vec<HWND>,
    }

    unsafe extern "system" fn enum_windows_proc(hwnd: HWND, lparam: LPARAM) -> BOOL {
        let target = &mut *(lparam as *mut EnumTarget);
        let mut window_pid: u32 = 0;
        GetWindowThreadProcessId(hwnd, &mut window_pid);
        if window_pid == target.pid
            && IsWindowVisible(hwnd) != 0
            && GetWindow(hwnd, GW_OWNER).is_null()
        {
            target.hwnds.push(hwnd);
        }
        1
    }

    unsafe fn top_level_windows_for_pid(pid: u32) -> Vec<HWND> {
        let mut target = EnumTarget {
            pid,
            hwnds: Vec::new(),
        };
        EnumWindows(
            Some(enum_windows_proc),
            &mut target as *mut EnumTarget as LPARAM,
        );
        target.hwnds
    }

    unsafe fn process_alive(pid: u32) -> bool {
        let handle = OpenProcess(SYNCHRONIZE, 0, pid);
        if handle.is_null() {
            return false;
        }
        let alive = WaitForSingleObject(handle, 0) == WAIT_TIMEOUT;
        CloseHandle(handle);
        alive
    }

    unsafe fn apply_icon_to_hwnd(hwnd: HWND, big: HICON, small: HICON) {
        let mut current_big: usize = 0;
        let _ = SendMessageTimeoutW(
            hwnd,
            WM_GETICON,
            ICON_BIG as usize,
            0,
            SMTO_ABORTIFHUNG,
            600,
            &mut current_big,
        );
        if current_big != big as usize {
            let mut result: usize = 0;
            let _ = SendMessageTimeoutW(
                hwnd,
                WM_SETICON,
                ICON_BIG as usize,
                big as isize,
                SMTO_ABORTIFHUNG,
                1000,
                &mut result,
            );
            let _ = SendMessageTimeoutW(
                hwnd,
                WM_SETICON,
                ICON_SMALL as usize,
                small as isize,
                SMTO_ABORTIFHUNG,
                1000,
                &mut result,
            );
        }
    }

    pub fn apply_window_badge<F>(
        env_key: &str,
        browser_exec: &Path,
        profile_dir: &Path,
        initial_pid: u32,
        color_hex: &str,
        badge_text: &str,
        find_pid: F,
    ) where
        F: Fn(&Path) -> Option<u32> + Send + 'static,
    {
        let slot = gen_slot(env_key);
        let generation = slot.fetch_add(1, Ordering::SeqCst) + 1;
        let browser_exec = browser_exec.to_path_buf();
        let profile_dir = profile_dir.to_path_buf();
        let color_hex = color_hex.to_string();
        let badge_text = badge_text.to_string();

        thread::spawn(move || unsafe {
            let Some((hicon_big, hicon_small)) =
                create_composite_hicons(&browser_exec, &color_hex, &badge_text)
            else {
                return;
            };

            let mut target_pid = initial_pid;
            let mut resolved_fallback = false;
            let started = Instant::now();

            loop {
                if slot.load(Ordering::SeqCst) != generation {
                    break;
                }
                let mut hwnds = if target_pid != 0 {
                    top_level_windows_for_pid(target_pid)
                } else {
                    Vec::new()
                };

                if hwnds.is_empty()
                    && !resolved_fallback
                    && (target_pid == 0
                        || !process_alive(target_pid)
                        || started.elapsed() >= Duration::from_secs(3))
                {
                    resolved_fallback = true;
                    if let Some(found) = find_pid(&profile_dir) {
                        target_pid = found;
                        hwnds = top_level_windows_for_pid(target_pid);
                    }
                }

                if hwnds.is_empty()
                    && resolved_fallback
                    && (target_pid == 0 || !process_alive(target_pid))
                {
                    break;
                }

                for hwnd in hwnds {
                    apply_icon_to_hwnd(hwnd, hicon_big, hicon_small);
                }

                let sleep_ms = if started.elapsed() < Duration::from_secs(12) {
                    500
                } else {
                    2500
                };
                thread::sleep(Duration::from_millis(sleep_ms));
            }

            if hicon_small != hicon_big {
                DestroyIcon(hicon_small);
            }
            DestroyIcon(hicon_big);
        });
    }
}

pub fn prepare_executable(
    app_data_dir: &Path,
    browser_exec: &Path,
    browser_slug: &str,
    env_key: &str,
    color_hex: &str,
    badge_text: &str,
) -> PathBuf {
    #[cfg(target_os = "macos")]
    {
        match macos::prepare_executable(
            app_data_dir,
            browser_exec,
            browser_slug,
            env_key,
            color_hex,
            badge_text,
        ) {
            Ok(path) => path,
            Err(error) => {
                eprintln!("[dock-badge] {error}，回退使用原始浏览器路径");
                browser_exec.to_path_buf()
            }
        }
    }
    #[cfg(not(target_os = "macos"))]
    {
        let _ = (app_data_dir, browser_slug, env_key, color_hex, badge_text);
        browser_exec.to_path_buf()
    }
}

pub fn apply_window_badge<F>(
    env_key: &str,
    browser_exec: &Path,
    profile_dir: &Path,
    pid: u32,
    color_hex: &str,
    badge_text: &str,
    find_pid: F,
) where
    F: Fn(&Path) -> Option<u32> + Send + 'static,
{
    #[cfg(target_os = "windows")]
    {
        windows::apply_window_badge(
            env_key,
            browser_exec,
            profile_dir,
            pid,
            color_hex,
            badge_text,
            find_pid,
        );
    }
    #[cfg(not(target_os = "windows"))]
    {
        let _ = (
            env_key,
            browser_exec,
            profile_dir,
            pid,
            color_hex,
            badge_text,
            find_pid,
        );
    }
}
