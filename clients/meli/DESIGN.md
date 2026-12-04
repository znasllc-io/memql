# Generated views in Meli

A view supplies the records the user can see, the actions they can take, and the current selection. The scene descriptor controls how Meli presents those records and actions. At render time, Meli binds each control to the current view. An app can appear in the directory as soon as it is available to that user.

## Layout and appearance

Use Meli’s current light or dark palette, typography, icon shapes and focus treatment throughout a generated view. Appearance is a device preference in Settings. Layout feedback can change the arrangement, grouping, density and spacing of the content. A list can use whitespace or subtle dividers between rows. Keep the receipt divider between separately requested batches distinct from row dividers.

Standalone generated views share a fixed heading, an action row, a centered content area, a group indicator on the right and a footer. Use the Hive’s responsive spacing for the title, subtitle and action row. Align the middle of the visible content with the current dot, even when there is just one group, and align text with the heading’s left edge. Measure the space between the fixed controls using the actual content and its section captions. In short landscape views, actions can sit beside the title. A requested directory batch size is an upper bound of up to 24 items. Changing groups replaces the middle content with a short, directional turn and fade. Reduced motion switches groups immediately.

Let the generated scene choose how to use that space. Settings presents choices under their Appearance or Workspace section. Keep a declared section caption when a filter or a user’s access leaves only one section. A section such as Workspace appears only when it contains an authorized choice.

Generated results keep their diagram, record, detail and summary sections in the scene’s order. Use the subtitle for app context and the action shelf to return to the previous view. Returning from a record or a diagram branch restores the group where it was opened.

Give each generated collection a heading and a quieter count, with a small ink dot between them. Align the visible centers of both text runs and the dot. Reserve the heading’s position above the cards for full, partial, single and empty groups. Show a range only when more records are available outside the current group. Search results use match counts.

Submitting a directory search adds its results to the current rail. Keep earlier groups reachable, including their fitted pages. A swipe, wheel gesture or rail dot moves through the same sequence. A user can return to an earlier group and start another search from there. Store the query and page position and rebuild its choices from the current catalog. Only user-directed turns within the same authorized catalog may animate outgoing cards.

## Actions

Save acts on the staged choice. Cancel discards it and returns to the originating view. Put contextual actions such as Search first in the action row. Follow them with the Hive’s dot separator and tinted navigation. Apps links to Your Hive and Settings, and Settings links to Your Hive and Apps, in that order. Measure the content with its applicable actions first. When it needs multiple pages, show left and right arrows at the lower left with descriptive accessible labels. Omit the entire pager when the content fits. Separate any paging or contextual actions from Cancel and Save with a small dot. Use the navigation blue for Save and the neutral treatment for Cancel. Keep the pair together when wrapping. Keep visual feedback at the lower right. Keep both arrows in place throughout a multi-page result and disable the unavailable direction at either end. The dot rail can still recall earlier searches when the current result fits on one page. Paging controls and the composer use the same measured boundaries.

Place visual feedback at the lower right of the generated content. Use a heart for Like, a thumbs-down for Dislike a circular arrow for Regenerate and a star for the default layout. Draw the icons directly on the canvas. Reveal them when the user hovers over or focuses the content, and give touch users a way to reveal them with a tap. Reserve their space so revealing feedback keeps the rest of the content still. Each icon needs an accessible name, a keyboard focus indicator and a touch target larger than its ink.

Submitting Regenerate adds a group to the current view and clears the composer. The user can ask Codex to choose an alternative or describe a layout change in their own words. Send the current scene, its available fields and controls, and a bounded sample of the user’s feedback for that view to Codex on Fleet. Validate the structured response against the view’s actual capabilities before rendering it. Turn the previous content out and center a small, irregular orbit of ink bees above the current status. Draw more bees at the leading edge and let them thin out along the trail. Use the active theme and a stationary swarm for reduced motion. Status text describes the work in progress. Keep the heading and its count in place.

The finished layout replaces the swarm in the same group. Earlier groups remain available while a revision is running and after it finishes. Completing a revision leaves the user on whichever group they are reading. If the request cannot be applied, explain it in the revision group and provide a way to try again. Rebuild earlier layouts from the choices the user can currently access.

Store layout choices with the scene. Keep record values, selected app IDs, permissions and action callbacks with the current view. Validate saved descriptors as well as new layouts against the allowed fields and values.

A heart records a like and can carry the user’s own words about what worked. Starring immediately likes that layout and makes it the default for this user and view. Clearing the star keeps the like. Disliking a layout removes its star and excludes it from reuse. On reopening, prefer the starred layout, then a liked layout, then the saved fallback. Rebind the chosen layout to the current records.

Only an explicit regeneration uses inference. Request Fleet’s configured fast Codex model with low reasoning effort for this bounded layout task. Allow 12 generation attempts per user across views per UTC calendar day. An attempt counts once it is reserved for dispatch, including a worker failure. Reopening, voting, changing the default and paging use the saved or active layout. Use a request ID so retrying a completed generation can return its saved result.
