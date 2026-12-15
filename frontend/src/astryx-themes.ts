import { stoneTheme } from '@astryxdesign/theme-stone/built';
import '@astryxdesign/theme-stone/theme.css';

export const themes = {
  stone: stoneTheme,
};

export type ThemeSlug = keyof typeof themes;
export const defaultThemeSlug: ThemeSlug = 'stone';
