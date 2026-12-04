# Generated views in Meli

A view supplies the records the user can see, the actions they can take, and the current selection. The scene descriptor controls how Meli presents those records and actions. At render time, Meli binds each control to the current view. An app can appear in the directory as soon as it is available to that user.

## Layout and appearance

Use Meli’s current light or dark palette, typography, icon shapes and focus treatment throughout a generated view. Appearance is a device preference in Settings. Layout feedback can change the arrangement, grouping, density and spacing of the content. A list can use whitespace or subtle dividers between rows. Keep the receipt divider between separately requested batches distinct from row dividers.

Use the Hive’s responsive spacing for the title, subtitle, action row and first content group in Apps and Settings. The action row scrolls with the heading so the next group can use the full canvas.

## Actions

Save and Cancel belong with the editable choices. Their position can change with the generated layout. Save acts on the staged choice. Cancel discards it and returns to the originating view. Put contextual actions such as Search first in the action row. Follow them with the Hive’s dot separator and tinted navigation. Apps links to Hive and Settings, and Settings links to Hive and Apps, in that order. Place paging controls with the generated content, and use the scene’s batch size for both those controls and typed or spoken paging. Render only the directions available in the current result set.

Place visual feedback at the lower right of the generated content. Use a heart for Like, a thumbs-down for Dislike and a circular arrow for Regenerate. Draw the three icons directly on the canvas. Reveal them when the user hovers over or focuses the content, and give touch users a way to reveal them with a tap. Reserve their space so revealing feedback keeps the rest of the content still. Each icon needs an accessible name, a keyboard focus indicator and a touch target larger than its ink.

Store layout choices with the scene. Keep record values, selected app IDs, permissions and action callbacks with the current view. Validate saved descriptors as well as new layouts against the allowed fields and values.
