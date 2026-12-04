# Generated views in Meli

A view supplies the records the user can see, the actions they can take, and the current selection. The scene descriptor controls how Meli presents those records and actions. At render time, Meli binds each control to the current view. An app can appear in the directory as soon as it is available to that user.

## Layout and appearance

Use Meli’s current light or dark palette, typography, icon shapes and focus treatment throughout a generated view. Appearance is a device preference in Settings. Layout feedback can change the arrangement, grouping, density and spacing of the content. A list can use whitespace or subtle dividers between rows. Keep the receipt divider between separately requested batches distinct from row dividers.

Use the Hive’s responsive spacing for the title, subtitle and action row in Apps and Settings. In a paged directory, keep the heading, action row and footer in place. Align the middle of the current group with the active dot on the right and align its text with the heading’s left edge. Measure the space between the fixed controls using the actual card text and layout. A requested batch size is an upper bound of up to 24 items. Changing groups replaces the middle content with a short, directional turn and fade. Reduced motion switches groups immediately.

## Actions

Save acts on the staged choice. Cancel discards it and returns to the originating view. Put contextual actions such as Search first in the action row. Follow them with the Hive’s dot separator and tinted navigation. Apps links to Your Hive and Settings, and Settings links to Your Hive and Apps, in that order. In a paged directory, keep Previous, Next, Save and Cancel at the lower left and visual feedback at the lower right. Reserve the pager’s space at both ends of the directory and disable unavailable directions. Paging controls and the composer use the same measured boundaries.

Place visual feedback at the lower right of the generated content. Use a heart for Like, a thumbs-down for Dislike and a circular arrow for Regenerate. Draw the three icons directly on the canvas. Reveal them when the user hovers over or focuses the content, and give touch users a way to reveal them with a tap. Reserve their space so revealing feedback keeps the rest of the content still. Each icon needs an accessible name, a keyboard focus indicator and a touch target larger than its ink.

Store layout choices with the scene. Keep record values, selected app IDs, permissions and action callbacks with the current view. Validate saved descriptors as well as new layouts against the allowed fields and values.
