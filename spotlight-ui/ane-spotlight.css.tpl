/*
 * ANE Spotlight: Omarchy theme template.
 *
 * Install:  cp ane-spotlight.css.tpl ~/.config/omarchy/themed/
 * Omarchy renders it on every theme switch into
 *   ~/.local/state/omarchy/current/theme/ane-spotlight.css
 * (older Omarchy: ~/.config/omarchy/current/theme/), which ANE Spotlight picks
 * up the next time it opens. Only colors live here; the Liquid Glass layout and
 * material (tint ~40 % dark / ~46 % light, sheen, rim, 28 px radius) stay in
 * style.css, and light themes (colors.toml `mode = "light"`) get their airier
 * tint, white text lift and grey selection pills from the launcher itself.
 */

@define-color ane_bg {{ background }};
@define-color ane_fg {{ foreground }};
/* muted pulled 40 % toward the foreground: stays legible on translucent glass */
@define-color ane_muted mix({{ muted }}, {{ foreground }}, 0.4);
@define-color ane_accent {{ accent }};
@define-color ane_green {{ green }};
@define-color ane_yellow {{ yellow }};
@define-color ane_red {{ red }};

@define-color ane_hairline alpha({{ foreground }}, 0.12);
/* Liquid Glass specular rim: white light on glass edges, pills and selection. */
@define-color ane_rim #ffffff;
@define-color ane_highlight alpha({{ foreground }}, 0.07);
@define-color ane_surface alpha({{ foreground }}, 0.06);
@define-color ane_surface_hover alpha({{ foreground }}, 0.10);

/* Text on accent-filled buttons follows the theme background, so light
 * themes get light text on a dark accent and dark themes the reverse. */
button.ane-btn.accent {
  color: {{ background }};
}
