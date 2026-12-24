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
