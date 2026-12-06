import { handleBsbRequest } from "../_proxy.js";

export async function onRequest(context) {
	return handleBsbRequest(context);
}
