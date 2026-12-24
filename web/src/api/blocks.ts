// 告诉服务端这个网页认得哪些后来加的块（契约 blocks），写了才给：改动的卡片（change；要办的是 change_todo，盯着的是 change_watch，固定支出是 change_fixed_cost）、家里说的那几轮里的卡片、
// 回答的出处（sources）、交了的小票（receipt）、haro 来找你的消息（outreach）、「haro 记得的」那一页的入口（memory）、
// 起草的邮件（mail）、连着记的几条日程合成一张（event_group，要和 change 一起写）。读记录（listTurns、listTurnVersions）和收事件流（stream.ts）带的是同一份：一边有一边没有的话，答完换成记录时
// 卡片、出处会忽然出来或者不见。
export const knownBlocks = ["change", "change_todo", "change_watch", "change_fixed_cost", "sources", "receipt", "outreach", "memory", "mail", "event_group"];

// 收事件流时多认一种：正在想、想了多久（契约 0.31.0）。答完就没有了，记录里不会有
export const streamBlocks = [...knownBlocks, "thinking"];
