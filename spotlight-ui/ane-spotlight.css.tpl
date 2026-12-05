/*
 * ANE Spotlight: Omarchy theme template.
 *
 * Install:  cp ane-spotlight.css.tpl ~/.config/omarchy/themed/
 * Omarchy renders it on every theme switch into
 *   ~/.local/state/omarchy/current/theme/ane-spotlight.css
 * (older Omarchy: ~/.config/omarchy/current/theme/), which ANE Spotlight picks
 * up the next time it opens. Only colors live here. The Liquid Glass layout and
 * material stay in style.css: tint ~60 % dark / ~70 % light, top-left caustic,
 * specular top bevel, bottom rim bounce, 32 px radius (Hyprland `rounding = 32`).
 * Light themes (colors.toml `mode = "light"`) get their white frosted pills, grey
 * selections, white text lift and fine grey outline from the launcher itself, so
 * the calculator hero, Quick Look and ANE Studio follow both kinds of theme.
 */

@define-color ane_bg {{ background }};
@define-color ane_fg {{ foreground }};
/* muted pulled 40 % toward the foreground: stays legible on translucent glass */
@define-color ane_muted mix({{ muted }}, {{ foreground }}, 0.4);
@define-color ane_accent {{ accent }};
@define-color ane_green {{ green }};
@define-color ane_yellow {{ yellow }};
@define-color ane_red {{ red }};

@define-color ane_hairline alpha({{ foreground }}, 0.10);
/* feathered dividers (under the search bar, between Apps sections, beside Quick Look) */
@define-color ane_divider alpha({{ foreground }}, 0.095);
/* Liquid Glass specular rim: white light on glass edges, pills and selection. */
@define-color ane_rim #ffffff;
@define-color ane_highlight alpha({{ foreground }}, 0.07);
@define-color ane_surface alpha({{ foreground }}, 0.055);
@define-color ane_surface_hover alpha({{ foreground }}, 0.10);

/* Text on accent-filled buttons follows the theme background, so light
 * themes get light text on a dark accent and dark themes the reverse. */
button.ane-btn.accent {
  color: {{ background }};
}

/* The calculator, Quick Look and Studio symbols take the theme's accent. */
.ane-thumb.calc image,
.ane-card-icon,
.ane-action-tile image {
  color: {{ accent }};
}
